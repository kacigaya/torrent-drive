package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/testkit"
)

const (
	qbitTestHash   = "0123456789abcdef0123456789abcdef01234567"
	qbitTestMagnet = "magnet:?xt=urn:btih:" + qbitTestHash + "&dn=Legal+Show+%5Btest%5D&tr=http%3A%2F%2Ftracker.invalid%2Fannounce"
)

type qbitClient struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
}

func newQbitService(t *testing.T) *Service {
	s := New(t.TempDir(), &drive.Client{})
	s.settings.Qbit = &QbitConfig{Listen: "127.0.0.1:0", Username: "arr", Password: "0123456789abcdef", Categories: map[string]QbitCategory{
		"radarr": {Folder: "movies-id", Path: "/data/Downloads/radarr"},
		"sonarr": {Folder: "series-id", Path: "/data/Downloads/sonarr"},
	}}
	return s
}

func newQbitClient(t *testing.T, s *Service) *qbitClient {
	t.Helper()
	c := &qbitClient{t: t, h: s.QbitHandler(s.settings.Qbit)}
	w := c.form("auth/login", url.Values{"username": {"arr"}, "password": {"0123456789abcdef"}})
	if w.Body.String() != "Ok." || len(w.Result().Cookies()) != 1 {
		t.Fatal("login failed", w.Code, w.Body)
	}
	c.cookie = w.Result().Cookies()[0]
	return c
}

func (c *qbitClient) do(r *http.Request) *httptest.ResponseRecorder {
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w
}

func (c *qbitClient) form(path string, v url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v2/"+path, strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(r)
}

func (c *qbitClient) get(path string) *httptest.ResponseRecorder {
	return c.do(httptest.NewRequest("GET", "/api/v2/"+path, nil))
}

func (c *qbitClient) torrents(category string) []qbitTorrent {
	c.t.Helper()
	w := c.get("torrents/info?category=" + category)
	var list []qbitTorrent
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || list == nil {
		c.t.Fatal("invalid torrent list", w.Code, w.Body)
	}
	return list
}

func TestQbitAPIRequiresLogin(t *testing.T) {
	s := newQbitService(t)
	c := &qbitClient{t: t, h: s.QbitHandler(s.settings.Qbit)}
	for _, login := range []url.Values{{}, {"username": {"arr"}}, {"username": {"arr"}, "password": {"wrong"}}, {"username": {"other"}, "password": {"0123456789abcdef"}}} {
		if w := c.form("auth/login", login); w.Body.String() != "Fails." || len(w.Result().Cookies()) != 0 {
			t.Fatal("bad login accepted", login)
		}
	}
	for _, cookie := range []*http.Cookie{nil, {Name: "SID", Value: ""}, {Name: "SID", Value: "guess"}} {
		c.cookie = cookie
		if c.get("app/webapiVersion").Code != 403 || c.get("torrents/info").Code != 403 || c.form("torrents/add", url.Values{"urls": {qbitTestMagnet}, "category": {"radarr"}}).Code != 403 {
			t.Fatal("API answered without a session")
		}
	}
	if list, _ := s.store.List(); len(list) != 0 {
		t.Fatal("unauthenticated request added a job")
	}
	if w := newQbitClient(t, s).get("app/webapiVersion"); w.Code != 200 || w.Body.String() != "2.11.0" {
		t.Fatal("session rejected", w.Code)
	}
}

func TestQbitAPIAddsListsAndRemovesMagnet(t *testing.T) {
	s := newQbitService(t)
	c := newQbitClient(t, s)
	if _, err := s.Submit(Submission{Folder: "manual-id", Magnet: qbitTestMagnet}); err != nil {
		t.Fatal(err)
	}
	if len(c.torrents("")) != 0 {
		t.Fatal("a dashboard job leaked into the qBittorrent API")
	}
	add := url.Values{"urls": {qbitTestMagnet}, "category": {"radarr"}, "stopped": {"False"}}
	for range 2 {
		if w := c.form("torrents/add", add); w.Code != 200 || w.Body.String() != "Ok." {
			t.Fatal("magnet rejected", w.Code, w.Body)
		}
	}
	list := c.torrents("radarr")
	if len(list) != 1 || list[0].Hash != qbitTestHash || list[0].State != "queuedDL" || list[0].Category != "radarr" || list[0].Name != "Legal Show [test]" {
		t.Fatalf("wrong torrent list: %+v", list)
	}
	if len(c.torrents("sonarr")) != 0 {
		t.Fatal("category filter ignored")
	}
	add.Set("category", "sonarr")
	if c.form("torrents/add", add).Code != 409 {
		t.Fatal("duplicate in another category accepted")
	}
	if c.get("torrents/properties?hash="+qbitTestHash).Code != 200 || c.get("torrents/properties?hash=missing").Code != 404 || c.get("torrents/files?hash="+qbitTestHash).Body.String() != "[]\n" {
		t.Fatal("wrong torrent details")
	}
	if c.form("torrents/delete", url.Values{"hashes": {strings.ToUpper(qbitTestHash)}, "deleteFiles": {"true"}}).Code != 200 || len(c.torrents("radarr")) != 0 {
		t.Fatal("torrent not removed")
	}
	saved, err := s.store.List()
	if err != nil || len(saved) != 1 || saved[0].Folder != "manual-id" {
		t.Fatal("delete removed the dashboard job", err)
	}
}

func TestQbitAPIRejectsUnusableSubmissions(t *testing.T) {
	s := newQbitService(t)
	c := newQbitClient(t, s)
	for _, source := range []string{"", "http://127.0.0.1/file.torrent", "magnet:?xt=urn:btih:" + qbitTestHash} {
		if w := c.form("torrents/add", url.Values{"urls": {source}, "category": {"radarr"}}); w.Body.String() != "Fails." {
			t.Fatal("bad source accepted", source, w.Body)
		}
	}
	if c.form("torrents/add", url.Values{"urls": {qbitTestMagnet}, "category": {"other"}}).Code != 409 {
		t.Fatal("unknown category accepted")
	}
	if list, _ := s.store.List(); len(list) != 0 {
		t.Fatal("rejected submission left a job")
	}
}

func TestQbitAPIAddsStoppedTorrentFile(t *testing.T) {
	s := newQbitService(t)
	c := newQbitClient(t, s)
	mi := testkit.Metainfo([]byte("arr fixture"), 16384)
	var body, metadata bytes.Buffer
	mi.Write(&metadata)
	form := multipart.NewWriter(&body)
	form.WriteField("category", "sonarr")
	form.WriteField("stopped", "True")
	file, _ := form.CreateFormFile("torrents", "release.torrent")
	file.Write(metadata.Bytes())
	form.Close()
	r := httptest.NewRequest("POST", "/api/v2/torrents/add", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	if w := c.do(r); w.Body.String() != "Ok." {
		t.Fatal("torrent file rejected", w.Code, w.Body)
	}
	list, err := s.store.List()
	if err != nil || len(list) != 1 || list[0].Folder != "series-id" || list[0].Status != jobs.Paused || list[0].Hash != mi.HashInfoBytes().HexString() {
		t.Fatalf("wrong job: %+v %v", list, err)
	}
	if saved, err := s.store.Torrent(list[0].ID); err != nil || !bytes.Equal(saved, metadata.Bytes()) {
		t.Fatal("torrent metadata not saved", err)
	}
}

func TestQbitTorrentStateAndPath(t *testing.T) {
	c, now := newQbitService(t).settings.Qbit, time.Now()
	for status, want := range map[string]string{jobs.Queued: "queuedDL", jobs.Running: "downloading", jobs.RetryWait: "stalledDL", jobs.Paused: "stoppedDL", jobs.Failed: "error"} {
		if got := c.torrent(&jobs.Job{Status: status, Category: "radarr"}, now); got.State != want || got.Progress != 0 {
			t.Fatal(status, got.State, got.Progress)
		}
	}
	j := &jobs.Job{Status: jobs.Complete, Category: "sonarr", Name: "Show", Finished: now.Add(-qbitMountDelay + time.Second), Files: []drive.Transfer{{Path: "Show/S01/one.mkv", Size: 4, Uploaded: 4}, {Path: "Show/two.mkv", Size: 4, Uploaded: 2}}}
	if got := c.torrent(j, now); got.State != "moving" || got.Progress != 0.75 || got.Size != 8 {
		t.Fatalf("completion reported before the mount refresh: %+v", got)
	}
	j.Finished = now.Add(-qbitMountDelay)
	if got := c.torrent(j, now); got.State != "stoppedUP" || got.ContentPath != "/data/Downloads/sonarr/Show" || got.SavePath != "/data/Downloads/sonarr" || got.RatioLimit != 0 || got.Ratio != 0 {
		t.Fatalf("wrong finished torrent: %+v", got)
	}
	j.Files = []drive.Transfer{{Path: "movie.mkv", Size: 1, Uploaded: 1}}
	if got := c.torrent(j, now); got.ContentPath != "/data/Downloads/sonarr/movie.mkv" {
		t.Fatal("wrong single-file path", got.ContentPath)
	}
}

func TestQbitDeleteStopsActiveTransfer(t *testing.T) {
	s := newQbitService(t)
	c := newQbitClient(t, s)
	c.form("torrents/add", url.Values{"urls": {qbitTestMagnet}, "category": {"radarr"}})
	list, _ := s.store.List()
	ctx, cancel := context.WithCancel(context.Background())
	s.active[list[0].ID] = cancel
	go func() {
		<-ctx.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, list[0].ID)
		s.store.Save(list[0])
	}()
	if w := c.form("torrents/delete", url.Values{"hashes": {qbitTestHash}}); w.Code != 200 || ctx.Err() == nil {
		t.Fatal("active transfer not stopped", w.Code)
	}
	if left, _ := s.store.List(); len(left) != 0 {
		t.Fatal("active transfer metadata stayed")
	}
}

func TestQbitConfigValidation(t *testing.T) {
	valid := `{"listen":"127.0.0.1:8090","username":"arr","password":"0123456789abcdef","categories":{"radarr":{"folder":"movies-id","path":"/data/Downloads/radarr"}}}`
	load := func(text string) error {
		name := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadQbitConfig(name)
		return err
	}
	if err := load(valid); err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{{"127.0.0.1:8090", ":8090"}, {"0123456789abcdef", "short"}, {`"arr"`, `""`}, {"movies-id", "root"}, {"movies-id", "bad/id"}, {"/data/Downloads/radarr", "Downloads"}, {"/data/Downloads/radarr", "/data/../etc"}, {`"listen"`, `"listne"`}, {`"radarr":{"folder":"movies-id","path":"/data/Downloads/radarr"}`, ""}} {
		if load(strings.Replace(valid, change[0], change[1], 1)) == nil {
			t.Fatal("invalid config accepted", change)
		}
	}
}

func TestQbitServesNextToControlSocket(t *testing.T) {
	if requireNoSwap() != nil {
		t.Skip("the worker needs a swap-free cgroup")
	}
	s := newQbitService(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.settings.Qbit.Listen = probe.Addr().String()
	socket := testControlSocket(t)
	if s.Serve(t.Context(), socket) == nil {
		t.Fatal("worker started without its qBittorrent API address")
	}
	probe.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, socket) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r, err := http.Get("http://" + s.settings.Qbit.Listen + "/api/v2/app/version")
		if err == nil {
			r.Body.Close()
			if r.StatusCode != 403 {
				t.Fatal("API open without login", r.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestQbitDeleteKeepsImportedTransferInDashboard(t *testing.T) {
	online := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online || !strings.HasSuffix(r.URL.Path, "/files/video-id") {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "video-id", "parents": []string{"library-id"}})
	}))
	defer server.Close()
	for _, want := range []string{"library-id", "movies-id"} {
		online = want == "library-id"
		s := newQbitService(t)
		s.drive = drive.NewForTest(server.URL, server.Client())
		c := newQbitClient(t, s)
		j := &jobs.Job{ID: jobs.NewID(), Hash: qbitTestHash, Category: "radarr", Folder: "movies-id", Status: jobs.Complete, Seeding: true, Files: []drive.Transfer{{Path: "Film/info.txt", ID: "text-id", Size: 1, Verified: true}, {Path: "Film/film.mkv", ID: "video-id", Size: 9, Verified: true}}}
		if err := s.store.Save(j); err != nil {
			t.Fatal(err)
		}
		if w := c.form("torrents/delete", url.Values{"hashes": {qbitTestHash}, "deleteFiles": {"true"}}); w.Code != 200 || len(c.torrents("")) != 0 {
			t.Fatal("imported transfer stayed in the app", w.Code)
		}
		kept, err := s.store.Find(j.ID)
		if err != nil || kept == nil || kept.Folder != want || !kept.Seeding || len(kept.Files) != 2 {
			t.Fatalf("imported transfer not kept as %s: %+v %v", want, kept, err)
		}
		if w := c.form("torrents/add", url.Values{"urls": {qbitTestMagnet}, "category": {"radarr"}}); w.Body.String() != "Ok." || len(c.torrents("radarr")) != 1 {
			t.Fatal("the same release cannot be requested again", w.Body)
		}
	}
}
