package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
	"github.com/kacigaya/torrent-drive/internal/testkit"
)

func testControlSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "td-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "control.sock")
}

func TestWorkerStateFailureStopsService(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(dir, &drive.Client{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := s.Serve(ctx, testControlSocket(t))
	if err == nil {
		t.Fatal("service stayed healthy after worker failure")
	}
	if ctx.Err() != nil {
		t.Fatal("service did not stop after worker failure")
	}
}

func TestStatusExcludesSessionAndMagnetSecrets(t *testing.T) {
	j := &jobs.Job{ID: jobs.NewID(), Magnet: "private tracker secret", Files: []drive.Transfer{{Session: "secret upload URL"}}}
	v := j.View()
	if v.ID != j.ID || v.Files != 1 {
		t.Fatal("invalid status view")
	}
}

func TestAttemptOutcomePreservesCheckpointOnClientRefresh(t *testing.T) {
	j := &jobs.Job{Status: "running", Attempts: 3, Files: []drive.Transfer{{Checkpoint: 8 << 20, Uploaded: 8 << 20, Session: "private-session"}}}
	finishAttempt(j, swarm.ErrRecycleClient, false, false, 0)
	if j.Status != "queued" || j.Attempts != 3 || j.Error != "" || j.Files[0].Checkpoint != 8<<20 || j.Files[0].Session != "private-session" {
		t.Fatal("client refresh changed durable progress or retry budget")
	}
	finishAttempt(j, context.Canceled, false, true, 0)
	if j.Status != "paused" {
		t.Fatal("pause lost")
	}
	finishAttempt(j, context.Canceled, true, true, 0)
	if j.Status != "queued" {
		t.Fatal("shutdown did not queue work")
	}
	finishAttempt(j, errors.New("failure"), false, false, 0)
	if j.Attempts != 4 || j.Status != "retry_wait" || j.RetryAt.IsZero() {
		t.Fatal("failure retry state invalid")
	}
	finishAttempt(j, nil, false, false, 0)
	if j.Status != "complete" || j.Error != "" || !j.RetryAt.IsZero() {
		t.Fatal("completion kept stale error state")
	}
}

func TestClientRefreshWithoutProgressUsesFailureBackoff(t *testing.T) {
	j := &jobs.Job{Attempts: 1, Files: []drive.Transfer{{Uploaded: 8 << 20, Checkpoint: 8 << 20}}}
	finishAttempt(j, swarm.ErrRecycleClient, false, false, 8<<20)
	if j.Status != "retry_wait" || j.Attempts != 2 || j.Error == "" || j.RetryAt.IsZero() {
		t.Fatal("client refresh spun without progress")
	}
}

func TestPauseDuringRefreshStaysPaused(t *testing.T) {
	j := &jobs.Job{Files: []drive.Transfer{{Uploaded: 16 << 20}}, Attempts: 1}
	finishAttempt(j, swarm.ErrRecycleClient, false, true, 8<<20)
	if j.Status != "paused" || j.Attempts != 1 {
		t.Fatal("accepted pause was lost during refresh")
	}
}

func TestPrivateAndUnknownTorrentsDisablePublicDiscovery(t *testing.T) {
	s := New(t.TempDir(), &drive.Client{})
	j := &jobs.Job{ID: jobs.NewID()}
	if allow, known, err := s.discoveryPolicy(j); err != nil || allow || known {
		t.Fatal("unknown magnet enabled public discovery")
	}
	j.PublicDiscovery = true
	if allow, known, err := s.discoveryPolicy(j); err != nil || !allow || known {
		t.Fatal("explicit public discovery was ignored")
	}
	mi := testkit.Metainfo([]byte("privacy fixture"), 16384)
	info, _ := mi.UnmarshalInfo()
	private := true
	info.Private = &private
	mi.InfoBytes, _ = bencode.Marshal(&info)
	f, err := os.Create(filepath.Join(s.store.Dir, j.ID+".torrent"))
	if err != nil {
		t.Fatal(err)
	}
	mi.Write(f)
	f.Close()
	if allow, known, err := s.discoveryPolicy(j); err != nil || allow || !known {
		t.Fatal("private torrent enabled DHT or PEX", err)
	}
	private = false
	info.Private = &private
	mi.InfoBytes, _ = bencode.Marshal(&info)
	f, err = os.Create(filepath.Join(s.store.Dir, j.ID+".torrent"))
	if err != nil {
		t.Fatal(err)
	}
	mi.Write(f)
	f.Close()
	if allow, known, err := s.discoveryPolicy(j); err != nil || !allow || !known {
		t.Fatal("known public torrent discovery disabled", err)
	}
}

func TestTrackerlessMagnetRequiresPublicDiscoveryOptIn(t *testing.T) {
	s := New(t.TempDir(), &drive.Client{})
	magnet := "magnet:?xt=urn:btih:0123456789012345678901234567890123456789"
	if _, err := s.Submit(Submission{Folder: "parent-id", Magnet: magnet}); err == nil {
		t.Fatal("trackerless private-safe magnet queued without discovery")
	}
	if _, err := s.Submit(Submission{Folder: "parent-id", Magnet: magnet, PublicDiscovery: true}); err != nil {
		t.Fatal("public magnet opt-in rejected", err)
	}
}

func TestPeerUploadRequiresWorkerUploadRate(t *testing.T) {
	s := New(t.TempDir(), &drive.Client{})
	req := Submission{Folder: "parent-id", Magnet: "magnet:?xt=urn:btih:0123456789012345678901234567890123456789&tr=http%3A%2F%2Ftracker.invalid%2Fannounce", PeerUpload: true}
	if _, err := s.Submit(req); err == nil {
		t.Fatal("peer upload queued while worker uploads are off")
	}
	s.settings.UploadRate = 64
	j, err := s.Submit(req)
	if err != nil || !j.PeerUpload {
		t.Fatal("peer upload opt-in not saved", err)
	}
}

func TestControlledRefreshStopsAndResumesFromDriveCheckpoint(t *testing.T) {
	original := swarm.MaxPeerDataPerClient
	swarm.MaxPeerDataPerClient = 12 << 20
	defer func() { swarm.MaxPeerDataPerClient = original }()
	window := swarm.WindowBytes
	swarm.WindowBytes = 1 << 20
	defer func() { swarm.WindowBytes = window }()
	runtime.GC()
	data := bytes.Repeat([]byte("x"), 20<<20)
	mi := testkit.Metainfo(data, 1<<20)
	info, _ := mi.UnmarshalInfo()
	info.Name = "legal.txt"
	private := true
	info.Private = &private
	mi.InfoBytes, _ = bencode.Marshal(&info)
	seed := testkit.StartSeeder(t, data, mi)
	host, portText, _ := net.SplitHostPort(seed.ListenAddrs()[0].String())
	var port int
	fmt.Sscan(portText, &port)
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := bencode.Marshal(struct {
			Interval int `bencode:"interval"`
			Peers    []struct {
				IP   string `bencode:"ip"`
				Port int    `bencode:"port"`
			} `bencode:"peers"`
		}{30, []struct {
			IP   string `bencode:"ip"`
			Port int    `bencode:"port"`
		}{{host, port}}})
		w.Write(body)
	}))
	defer tracker.Close()
	mi.Announce = tracker.URL + "/announce"
	var metadata bytes.Buffer
	mi.Write(&metadata)
	fake := testkit.NewFakeDrive(t)
	d := drive.NewForTest(fake.Server.URL, fake.Server.Client())
	dir := t.TempDir()
	store := jobs.Store{Dir: dir}
	socket := testControlSocket(t)
	s := New(dir, d)
	j, err := s.Submit(Submission{Folder: "parent-id", Torrent: metadata.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = s.Serve(ctx, socket); !errors.Is(err, swarm.ErrRecycleClient) {
		t.Fatal("controlled refresh did not stop the service", err)
	}
	jobs, err := store.List()
	if err != nil || len(jobs) != 1 {
		t.Fatal("missing saved refresh state", err)
	}
	if jobs[0].Status != "queued" || jobs[0].Attempts != 0 || jobs[0].Files[0].Checkpoint != drive.ChunkSize || jobs[0].Files[0].Session == "" {
		b, _ := json.Marshal(jobs[0].View())
		t.Fatalf("refresh did not preserve first checkpoint: %s", b)
	}
	swarm.MaxPeerDataPerClient = original
	resumeCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- New(dir, d).Serve(resumeCtx, socket) }()
	for {
		jobs, err = store.List()
		if err != nil {
			t.Fatal(err)
		}
		if jobs[0].ID == j.ID && jobs[0].Status == "complete" {
			break
		}
		if jobs[0].Status == "retry_wait" || jobs[0].Status == "failed" {
			t.Fatal("resumed upload failed", jobs[0].Error)
		}
		select {
		case <-ctx.Done():
			t.Fatal("resumed upload timed out")
		case <-time.After(20 * time.Millisecond):
		}
	}
	stop()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestClearRemovesInactiveJobs(t *testing.T) {
	dir := t.TempDir()
	store := jobs.Store{Dir: dir}
	s := New(dir, &drive.Client{})
	done1, done2, queued, paused := &jobs.Job{ID: jobs.NewID(), Status: "complete"}, &jobs.Job{ID: jobs.NewID(), Status: "complete"}, &jobs.Job{ID: jobs.NewID(), Status: "queued"}, &jobs.Job{ID: jobs.NewID(), Status: "paused"}
	for _, j := range []*jobs.Job{done1, done2, queued, paused} {
		if err := store.Save(j); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, done1.ID+".torrent"), []byte("metadata"), 0600); err != nil {
		t.Fatal(err)
	}
	post := func(path string) int {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("POST", path, nil))
		return w.Code
	}
	s.active[queued.ID] = func() {}
	if post("/jobs/"+queued.ID+"/clear") != 409 {
		t.Fatal("cleared the active job")
	}
	delete(s.active, queued.ID)
	if post("/jobs/"+paused.ID+"/clear") != 204 {
		t.Fatal("cannot remove a paused job")
	}
	if post("/jobs/"+done1.ID+"/clear") != 204 {
		t.Fatal("cannot clear a completed job")
	}
	if _, err := os.Stat(filepath.Join(dir, done1.ID+".torrent")); !os.IsNotExist(err) {
		t.Fatal("torrent metadata stayed after clear")
	}
	if post("/jobs/clear-completed") != 204 {
		t.Fatal("cannot clear completed jobs")
	}
	jobs, err := store.List()
	if err != nil || len(jobs) != 1 || jobs[0].ID != queued.ID {
		t.Fatal("clear changed the wrong jobs")
	}
}

func TestQueueLimitIgnoresFinishedJobs(t *testing.T) {
	s := New(t.TempDir(), &drive.Client{})
	save := func(count int, status string) {
		for range count {
			if err := s.store.Save(&jobs.Job{ID: jobs.NewID(), Status: status}); err != nil {
				t.Fatal(err)
			}
		}
	}
	save(jobs.MaxJobs+4, jobs.Complete)
	for _, status := range []string{jobs.Queued, jobs.Running, jobs.RetryWait, jobs.Paused, jobs.Failed} {
		save(3, status)
	}
	req := Submission{Folder: "parent-id", Magnet: "magnet:?xt=urn:btih:0123456789012345678901234567890123456789", PublicDiscovery: true}
	if _, err := s.Submit(req); err != nil {
		t.Fatal("finished jobs blocked a new job", err)
	}
	if _, err := s.Submit(req); err == nil {
		t.Fatal("queue accepted more than 16 unfinished jobs")
	}
}

func blockingDrive(t *testing.T) *drive.Client {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(server.Close)
	return drive.NewForTest(server.URL, server.Client())
}

func waitForStatuses(t *testing.T, s *Service, want ...string) []*jobs.Job {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		list, err := s.store.List()
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		for _, j := range list {
			got = append(got, j.Status)
		}
		if slices.Equal(got, want) {
			return list
		}
	}
	t.Fatalf("job statuses are %v, want %v", got, want)
	return nil
}

func queueJobs(t *testing.T, s *Service, count int) {
	t.Helper()
	for i := range count {
		if err := s.store.Save(&jobs.Job{ID: jobs.NewID(), Folder: "parent-id", Status: jobs.Queued, Created: time.Unix(int64(i), 0)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoopRunsThreeTransfersAndFillsFreedSlot(t *testing.T) {
	s := New(t.TempDir(), blockingDrive(t))
	queueJobs(t, s, 5)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- s.loop(ctx) }()
	list := waitForStatuses(t, s, "running", "running", "running", "queued", "queued")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/jobs/"+list[1].ID+"/pause", nil))
	if w.Code != 202 {
		t.Fatal("cannot pause one of several transfers", w.Code)
	}
	waitForStatuses(t, s, "running", "paused", "running", "running", "queued")
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitForStatuses(t, s, "queued", "paused", "queued", "queued", "queued")
	if len(s.active) != 0 {
		t.Fatal("stopped transfers stayed active")
	}
}

func TestLoopFailureRequeuesOtherTransfers(t *testing.T) {
	s := New(t.TempDir(), blockingDrive(t))
	queueJobs(t, s, 2)
	done := make(chan error, 1)
	go func() { done <- s.loop(t.Context()) }()
	waitForStatuses(t, s, "running", "running")
	broken := filepath.Join(s.store.Dir, "broken.json")
	if err := os.WriteFile(broken, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("state failure was hidden")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("loop did not stop its transfers")
	}
	os.Remove(broken)
	waitForStatuses(t, s, "queued", "queued")
}
