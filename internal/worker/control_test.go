package worker

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/testkit"
	"golang.org/x/time/rate"
)

const testPiece = 64 << 10

func threeFiles() ([]byte, *metainfo.MetaInfo) {
	data := make([]byte, 12*testPiece)
	for i := range data {
		data[i] = byte(i * 7 >> 5)
	}
	info := metainfo.Info{Name: "Legal", PieceLength: testPiece, Files: []metainfo.FileInfo{
		{Path: []string{"extras", "one.bin"}, Length: 4 * testPiece},
		{Path: []string{"main", "two.bin"}, Length: 3 * testPiece},
		{Path: []string{"three.bin"}, Length: 5 * testPiece},
	}}
	for off := 0; off < len(data); off += testPiece {
		sum := sha1.Sum(data[off : off+testPiece])
		info.Pieces = append(info.Pieces, sum[:]...)
	}
	b, err := bencode.Marshal(info)
	if err != nil {
		panic(err)
	}
	return data, &metainfo.MetaInfo{InfoBytes: b}
}

type treeFile struct {
	name, mime, parent string
	total              int
	data               []byte
}

type treeDrive struct {
	mu    sync.Mutex
	files map[string]*treeFile
}

func newTreeDrive(t *testing.T) (*treeDrive, *drive.Client) {
	t.Helper()
	d := &treeDrive{files: map[string]*treeFile{"parent-id": {name: "destination", mime: drive.FolderType}}}
	ids := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f := d.files[id]
		switch {
		case id == "generateIds":
			ids++
			json.NewEncoder(w).Encode(map[string][]string{"ids": {fmt.Sprint("id-", ids)}})
		case r.Method == "POST":
			var body struct {
				ID, Name, MimeType string
				Parents            []string
			}
			json.NewDecoder(r.Body).Decode(&body)
			total, _ := strconv.Atoi(r.Header.Get("X-Upload-Content-Length"))
			d.files[body.ID] = &treeFile{name: body.Name, mime: body.MimeType, parent: body.Parents[0], total: total}
			w.Header().Set("Location", server.URL+"/upload/"+body.ID)
		case r.Method == "PUT":
			b, _ := io.ReadAll(r.Body)
			f.data = append(f.data, b...)
			if len(f.data) < f.total {
				w.WriteHeader(308)
			}
		case f == nil || len(f.data) < f.total:
			w.WriteHeader(404)
		case r.URL.Query().Get("alt") == "media":
			var start, end int
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
			w.WriteHeader(206)
			w.Write(f.data[start : end+1])
		default:
			sum := md5.Sum(f.data)
			json.NewEncoder(w).Encode(map[string]any{"id": id, "name": f.name, "mimeType": f.mime, "parents": []string{f.parent}, "size": strconv.Itoa(len(f.data)), "md5Checksum": hex.EncodeToString(sum[:])})
		}
	}))
	t.Cleanup(server.Close)
	return d, drive.NewForTest(server.URL, server.Client())
}

func (d *treeDrive) names() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var names []string
	for _, f := range d.files {
		names = append(names, f.name)
	}
	slices.Sort(names)
	return names
}

func peerTracker(t *testing.T, address string) string {
	t.Helper()
	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, _ := bencode.Marshal(map[string]any{"interval": 30, "peers": []map[string]any{{"ip": host, "port": port}}})
		w.Write(b)
	}))
	t.Cleanup(tracker.Close)
	return tracker.URL + "/announce"
}

func TestMagnetWaitsForSelectionThenSavesAndSeedsOnlySelectedFile(t *testing.T) {
	data, mi := threeFiles()
	seeder := testkit.StartSeeder(t, data, mi)
	stored, d := newTreeDrive(t)
	s := New(t.TempDir(), d)
	hash := mi.HashInfoBytes()
	tracker := peerTracker(t, seeder.ListenAddrs()[0].String())
	j, err := s.Submit(Submission{Folder: "parent-id", ChooseFiles: true, Magnet: "magnet:?xt=urn:btih:" + hash.HexString() + "&tr=" + url.QueryEscape(tracker)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.loop(ctx) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	if list := waitForStatuses(t, s, jobs.Paused); !list[0].View().Choosing || len(list[0].Files) != 3 {
		t.Fatalf("magnet did not wait for a selection: %+v", list[0].View())
	}
	if names := stored.names(); len(names) != 1 {
		t.Fatal("Drive changed before the selection", names)
	}
	if w := callWorker(s, "POST", "/jobs/"+j.ID+"/files", map[string]any{"selected": []int{1}}); w.Code != 204 {
		t.Fatal("selection rejected", w.Code, w.Body)
	}
	view := waitForStatuses(t, s, jobs.Complete)[0].View()
	if view.Files != 1 || view.Skipped != 2 || view.Total != 3*testPiece || view.Uploaded != view.Total || view.Verified != 1 {
		t.Fatalf("wrong result: %+v", view)
	}
	if names := stored.names(); !slices.Equal(names, []string{"Legal", "destination", "main", "two.bin"}) {
		t.Fatal("Drive holds the wrong files", names)
	}
	want := data[4*testPiece : 7*testPiece]
	if got := stored.files[view.Results[0].ID].data; !bytes.Equal(got, want) {
		t.Fatal("selected file differs")
	}

	setRatio := func(ratio float64) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.settings.UploadRate, s.settings.SeedRatio = 1024, ratio
	}
	setRatio(1)
	s.uploads.SetLimit(rate.Inf)
	defer s.seeds.close()
	if err := s.startSeeding(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	s.countSeeding()
	if seeding, _ := s.seeds.status(j.ID); !seeding {
		t.Fatal("seeding stopped below the ratio limit")
	}
	client, leecher := testkit.StartLeecher(t, mi)
	for deadline := time.Now().Add(20 * time.Second); leecher.Files()[1].BytesCompleted() < int64(len(want)); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("leecher did not get the selected file")
		}
		s.seeds.torrents[j.ID].AddClientPeer(client)
	}
	if leecher.BytesCompleted() != int64(len(want)) {
		t.Fatal("seed offered files it does not hold")
	}
	s.countSeeding()
	saved, _ := s.store.Find(j.ID)
	if seeding, _ := s.seeds.status(j.ID); seeding || saved.Seeding || saved.Seeded < int64(len(want)) || saved.Error != "" {
		t.Fatalf("ratio limit did not stop seeding: seeding=%v saved=%v bytes=%d", seeding, saved.Seeding, saved.Seeded)
	}
	if err := s.startSeeding(ctx, j.ID); err == nil {
		t.Fatal("seeding restarted above the ratio limit")
	}
	setRatio(0)
	if err := s.startSeeding(ctx, j.ID); err != nil {
		t.Fatal("no limit still blocks seeding", err)
	}
}

func TestSelectionRules(t *testing.T) {
	_, mi := threeFiles()
	var metadata bytes.Buffer
	mi.Write(&metadata)
	s := New(t.TempDir(), &drive.Client{})
	j, err := s.Submit(Submission{Folder: "parent-id", ChooseFiles: true, Torrent: metadata.Bytes()})
	if err != nil || !j.View().Choosing || j.Name != "Legal" {
		t.Fatal("torrent file did not wait for a selection", err)
	}
	path := "/jobs/" + j.ID + "/files"
	for _, selected := range [][]int{nil, {-1}, {3}} {
		if w := callWorker(s, "POST", path, map[string]any{"selected": selected}); w.Code != 400 {
			t.Fatal("invalid selection accepted", selected, w.Code)
		}
	}
	s.active[j.ID] = func() {}
	if w := callWorker(s, "POST", path, map[string]any{"selected": []int{0}}); w.Code != 409 {
		t.Fatal("active transfer changed its files", w.Code)
	}
	delete(s.active, j.ID)
	j.Status, j.ChooseFiles, j.Files[2].Verified = jobs.Paused, false, true
	s.save(j)
	if w := callWorker(s, "POST", path, map[string]any{"selected": []int{0}}); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ := s.store.Find(j.ID)
	if saved.Status != jobs.Paused || saved.Files[0].Skip || !saved.Files[1].Skip || saved.Files[2].Skip {
		t.Fatalf("wrong selection: %+v", saved)
	}
	var files []fileView
	if err := json.Unmarshal(callWorker(s, "GET", path, nil).Body.Bytes(), &files); err != nil || len(files) != 3 || files[0].Path != "Legal/extras/one.bin" || files[1].Selected || !files[2].Verified {
		t.Fatal("wrong file list", files, err)
	}
	saved.Status = jobs.Complete
	s.save(saved)
	if w := callWorker(s, "POST", path, map[string]any{"selected": []int{0}}); w.Code != 409 {
		t.Fatal("complete transfer changed its files", w.Code)
	}
}

func TestQueueMovesSkipActiveAndFinishedJobs(t *testing.T) {
	s := New(t.TempDir(), &drive.Client{})
	queueJobs(t, s, 5)
	list, _ := s.store.List()
	var ids []string
	for _, j := range list {
		ids = append(ids, j.ID)
	}
	list[0].Status = jobs.Complete
	s.save(list[0])
	s.active[ids[2]] = func() {}
	move := func(id, action string, code int) {
		t.Helper()
		if w := callWorker(s, "POST", "/jobs/"+id+"/"+action, nil); w.Code != code {
			t.Fatal(action, w.Code, w.Body)
		}
	}
	move(ids[4], "up", 204)
	move(ids[4], "up", 204)
	move(ids[4], "up", 204)
	move(ids[3], "down", 204)
	move(ids[2], "up", 409)
	move(ids[0], "up", 409)
	next, err := s.next()
	if err != nil || next.ID != ids[4] {
		t.Fatal("moved job is not next", err)
	}
	if _, err := s.Submit(Submission{Folder: "parent-id", Magnet: qbitTestMagnet}); err != nil {
		t.Fatal(err)
	}
	delete(s.active, ids[2])
	list, _ = s.store.List()
	var got []string
	for _, j := range list[:5] {
		got = append(got, j.ID)
	}
	if want := []string{ids[0], ids[2], ids[4], ids[1], ids[3]}; !slices.Equal(got, want) || list[5].Hash != qbitTestHash {
		t.Fatalf("queue order is %v, want %v", got, want)
	}
}
