package worker

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"golang.org/x/time/rate"
)

const testClientJSON = `{"installed":{"client_id":"test-client","client_secret":"test-secret"}}`

func newSettingsService(t *testing.T, dir string, launch Settings) *Service {
	t.Helper()
	d, err := drive.New(CredentialPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	s := New(dir, d)
	if err := s.Configure(launch); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stopQbit(context.Background()) })
	return s
}

func callWorker(s *Service, method, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(b))))
	return w
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func arrSettings(listen, password string, categories ...string) Settings {
	c := &QbitConfig{Listen: listen, Username: "arr", Password: password, Categories: map[string]QbitCategory{}}
	for _, name := range categories {
		c.Categories[name] = QbitCategory{Folder: name + "-id", Path: "/data/" + name}
	}
	return Settings{DefaultFolder: "folder-id", UploadRate: 512, DownloadRate: 2048, Transfers: 2, Qbit: c}
}

func TestSavedSettingsReplaceLaunchSettingsAndHidePassword(t *testing.T) {
	const password = "0123456789abcdef"
	dir := t.TempDir()
	launch := Settings{UploadRate: 1024, Qbit: arrSettings(freeAddress(t), password, "radarr", "sonarr").Qbit}
	s := newSettingsService(t, dir, launch)
	next := arrSettings(freeAddress(t), "", "radarr")
	w := callWorker(s, "POST", "/settings", next)
	if w.Code != 200 || strings.Contains(w.Body.String(), password) {
		t.Fatal("save failed or exposed the password", w.Code)
	}
	if w = callWorker(s, "GET", "/settings", nil); strings.Contains(w.Body.String(), password) || !strings.Contains(w.Body.String(), `"arr_listening":true`) {
		t.Fatal("settings expose the password or hide the listener state")
	}
	if info, err := os.Stat(settingsPath(dir)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("settings file is not private", err)
	}
	if list, err := s.store.List(); err != nil || len(list) != 0 {
		t.Fatal("settings broke the job list", err)
	}
	got := newSettingsService(t, dir, launch).currentSettings()
	if got.UploadRate != 512 || got.DownloadRate != 2048 || got.Transfers != 2 || got.Qbit.Password != password || len(got.Qbit.Categories) != 1 {
		t.Fatalf("saved settings did not replace launch settings: %d %d %d %d", got.UploadRate, got.DownloadRate, got.Transfers, len(got.Qbit.Categories))
	}
}

func TestInvalidSettingsAreRejectedAndNotSaved(t *testing.T) {
	s := newSettingsService(t, t.TempDir(), Settings{})
	for name, change := range map[string]func(*Settings){
		"root folder":     func(c *Settings) { c.DefaultFolder = "root" },
		"script link":     func(c *Settings) { c.QBittorrentURL = "javascript:alert(1)" },
		"credential link": func(c *Settings) { c.QBittorrentURL = "https://user:pass@example.com" },
		"upload rate":     func(c *Settings) { c.UploadRate = MaxRate + 1 },
		"download rate":   func(c *Settings) { c.DownloadRate = 0 },
		"transfers":       func(c *Settings) { c.Transfers = 4 },
		"seed ratio":      func(c *Settings) { c.SeedRatio = 101 },
		"short password":  func(c *Settings) { c.Qbit = arrSettings("127.0.0.1:0", "short", "radarr").Qbit },
		"no category":     func(c *Settings) { c.Qbit = arrSettings("127.0.0.1:0", "0123456789abcdef").Qbit },
	} {
		next := Settings{DownloadRate: 2048, Transfers: 1}
		change(&next)
		if w := callWorker(s, "POST", "/settings", next); w.Code != 400 {
			t.Errorf("%s returned %d", name, w.Code)
		}
	}
	if w := callWorker(s, "POST", "/settings", map[string]any{"unknown": true}); w.Code != 400 {
		t.Error("unknown field accepted")
	}
	if _, err := os.Stat(settingsPath(s.store.Dir)); !os.IsNotExist(err) {
		t.Error("rejected settings were saved")
	}
}

func TestQbitListenerFollowsSettings(t *testing.T) {
	const password = "0123456789abcdef"
	s := newSettingsService(t, t.TempDir(), Settings{})
	login := func(address, password string) string {
		r, err := http.PostForm("http://"+address+"/api/v2/auth/login", url.Values{"username": {"arr"}, "password": {password}})
		if err != nil {
			return "closed"
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return string(b)
	}
	first := freeAddress(t)
	if w := callWorker(s, "POST", "/settings", arrSettings(first, password, "radarr")); w.Code != 200 || login(first, password) != "Ok." {
		t.Fatal("API did not start", w.Code, w.Body)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if w := callWorker(s, "POST", "/settings", arrSettings(taken.Addr().String(), password, "radarr")); w.Code != 409 || login(first, password) != "Ok." {
		t.Fatal("a failed change stopped the working API", w.Code)
	}
	if s.currentSettings().Qbit.Listen != first {
		t.Fatal("a failed change was kept")
	}
	if w := callWorker(s, "POST", "/settings", arrSettings(first, "fedcba9876543210", "radarr")); w.Code != 200 || login(first, password) != "Fails." || login(first, "fedcba9876543210") != "Ok." {
		t.Fatal("new password not in use", w.Code)
	}
	if w := callWorker(s, "POST", "/settings", Settings{DownloadRate: 2048, Transfers: 1}); w.Code != 200 || login(first, password) != "closed" {
		t.Fatal("API still open after it was turned off", w.Code)
	}
}

func TestSettingsChangeRunningTransfers(t *testing.T) {
	s := New(t.TempDir(), blockingDrive(t))
	queueJobs(t, s, 3)
	s.settings.Transfers = 1
	limiter := s.trackDownload("running-job")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- s.loop(ctx) }()
	waitForStatuses(t, s, "running", "queued", "queued")
	seeding := &jobs.Job{ID: jobs.NewID(), Folder: "parent-id", Status: jobs.Complete, Seeding: true}
	if err := s.save(seeding); err != nil {
		t.Fatal(err)
	}
	if w := callWorker(s, "POST", "/settings", Settings{UploadRate: 0, DownloadRate: 512, Transfers: 2}); w.Code != 200 {
		t.Fatal("settings rejected", w.Code, w.Body)
	}
	waitForStatuses(t, s, "complete", "running", "running", "queued")
	if limiter.Limit() != rate.Limit(512<<10) {
		t.Fatal("running transfer kept its old download limit", limiter.Limit())
	}
	if saved, _ := s.store.Find(seeding.ID); saved.Seeding {
		t.Fatal("seeding continued with uploads off")
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDriveConnectionFromSettings(t *testing.T) {
	access := 403
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			io.WriteString(w, `{"access_token":"test-access","refresh_token":"test-refresh","token_type":"Bearer","expires_in":3600}`)
		case "www.googleapis.com":
			w.WriteHeader(access)
			io.WriteString(w, `{"files":[]}`)
		default:
			t.Error("unexpected host", r.URL.Host)
		}
		return w.Result(), nil
	})
	dir := t.TempDir()
	s := newSettingsService(t, dir, Settings{})
	queueJobs(t, s, 1)
	if j, _, err := s.claim(t.Context()); j != nil || err != nil {
		t.Fatal("a transfer started without Google Drive", err)
	}
	if w := callWorker(s, "POST", "/drive/connect", map[string]string{"client": ""}); w.Code != 400 {
		t.Fatal("sign-in started without an OAuth client", w.Code)
	}
	start := func(client string) string {
		t.Helper()
		w := callWorker(s, "POST", "/drive/connect", map[string]string{"client": client})
		var reply struct{ URL string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatal("sign-in did not start", w.Code, w.Body)
		}
		consent, _ := url.Parse(reply.URL)
		return "http://127.0.0.1:53682/callback?code=test-code&state=" + consent.Query().Get("state")
	}
	finish := func(address string) *httptest.ResponseRecorder {
		return callWorker(s, "POST", "/drive/finish", map[string]string{"address": address})
	}
	if w := finish(start(testClientJSON) + "wrong"); w.Code != 400 {
		t.Fatal("wrong state accepted", w.Code)
	}
	if w := finish(start(testClientJSON)); w.Code != 400 {
		t.Fatal("connection without Drive access accepted", w.Code)
	}
	if _, connected := s.drive.Credential(); connected {
		t.Fatal("failed connection is in use")
	}
	access = 200
	address := start(testClientJSON)
	s.active["job"] = func() {}
	if w := finish(address); w.Code != 409 {
		t.Fatal("connection changed during a transfer", w.Code)
	}
	delete(s.active, "job")
	w := finish(address)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"drive_connected":true`) || strings.Contains(w.Body.String(), "test-refresh") || strings.Contains(w.Body.String(), "test-secret") {
		t.Fatal("connection failed or exposed a secret", w.Code)
	}
	if w = finish(address); w.Code != 409 {
		t.Fatal("sign-in reused", w.Code)
	}
	if info, err := os.Stat(filepath.Join(dir, "settings", "oauth.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential file is not private", err)
	}
	if _, connected := newSettingsService(t, dir, Settings{}).drive.Credential(); !connected {
		t.Fatal("connection lost after a restart")
	}
	start("")
	if j, _, err := s.claim(t.Context()); j == nil || err != nil {
		t.Fatal("the queued transfer did not start after the connection", err)
	}
}
