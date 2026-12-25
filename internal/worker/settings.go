package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/kacigaya/torrent-drive/internal/auth"
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"golang.org/x/time/rate"
)

const (
	MaxRate         = 16 << 10
	minDownloadRate = 256
	maxSeedRatio    = 100
	flowLifetime    = 10 * time.Minute
	qbitRetryDelay  = 15 * time.Second
)

type Settings struct {
	DefaultFolder  string      `json:"default_folder"`
	QBittorrentURL string      `json:"qbittorrent_url"`
	UploadRate     int         `json:"upload_rate"`
	DownloadRate   int         `json:"download_rate"`
	Transfers      int         `json:"transfers"`
	SeedRatio      float64     `json:"seed_ratio"`
	Qbit           *QbitConfig `json:"arr"`
}

type settingsView struct {
	Settings
	Saved          bool `json:"saved"`
	DriveConnected bool `json:"drive_connected"`
	QbitListening  bool `json:"arr_listening"`
}

func ValidFolder(id string) bool { return drive.ValidID(id) && id != "root" }

func ValidLink(link string) bool {
	u, err := url.Parse(link)
	return err == nil && u.Host != "" && u.User == nil && (u.Scheme == "http" || u.Scheme == "https") && u.RawQuery == "" && u.Fragment == ""
}

func (c Settings) validate() error {
	switch {
	case c.DefaultFolder != "" && !ValidFolder(c.DefaultFolder):
		return errors.New("default folder must be a Google Drive folder ID")
	case c.QBittorrentURL != "" && !ValidLink(c.QBittorrentURL):
		return errors.New("qBittorrent link must be an HTTP(S) URL without credentials or query parameters")
	case c.UploadRate < 0 || c.UploadRate > MaxRate:
		return errors.New("upload limit must be 0 to 16384 KiB/s")
	case c.DownloadRate < minDownloadRate || c.DownloadRate > MaxRate:
		return errors.New("download limit must be 256 to 16384 KiB/s")
	case c.Transfers < 1 || c.Transfers > maxTransfers:
		return errors.New("simultaneous transfers must be 1 to 3")
	case c.SeedRatio < 0 || c.SeedRatio > maxSeedRatio:
		return errors.New("ratio limit must be 0 to 100")
	case c.Qbit != nil:
		return c.Qbit.validate()
	}
	return nil
}

func settingsPath(stateDir string) string {
	return filepath.Join(stateDir, "settings", "settings.json")
}

func CredentialPath(stateDir string) string { return filepath.Join(stateDir, "settings", "oauth.json") }

func writePrivate(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	return jobs.AtomicWrite(name, b)
}

func decodeStrict(r io.Reader, v any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var trailing json.RawMessage
	if decoder.Decode(&trailing) != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

func (s *Service) Configure(launch Settings) error {
	defaults := Settings{DownloadRate: MaxRate, Transfers: maxTransfers}
	launch.DownloadRate, launch.Transfers = defaults.DownloadRate, defaults.Transfers
	b, err := os.ReadFile(settingsPath(s.store.Dir))
	switch {
	case err == nil:
		launch = defaults
		if decodeStrict(bytes.NewReader(b), &launch) != nil {
			return errors.New("invalid saved settings")
		}
	case !errors.Is(err, os.ErrNotExist):
		return errors.New("cannot read saved settings")
	}
	if err := launch.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = b != nil
	s.setSettings(launch)
	return nil
}

func (s *Service) currentSettings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

func (s *Service) setSettings(next Settings) {
	s.settings = next
	for _, limiter := range s.downloads {
		limiter.SetLimit(rate.Limit(next.DownloadRate << 10))
	}
	if next.UploadRate > 0 {
		s.uploads.SetLimit(rate.Limit(next.UploadRate << 10))
		s.seeds.cache.reads.SetLimit(2 * s.uploads.Limit() / seedBlock)
	}
	for _, t := range s.sharing {
		if next.UploadRate > 0 {
			t.AllowDataUpload()
		} else {
			t.DisallowDataUpload()
		}
	}
}

func (s *Service) writeSettings(w http.ResponseWriter) {
	s.mu.Lock()
	view := settingsView{Settings: s.settings, Saved: s.saved}
	s.mu.Unlock()
	view.QbitListening = s.qbitServer != nil
	_, view.DriveConnected = s.drive.Credential()
	if view.Qbit != nil {
		config := *view.Qbit
		config.Password = ""
		view.Qbit = &config
	}
	writeJSON(w, 200, view)
}

func (s *Service) showSettings(w http.ResponseWriter, _ *http.Request) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	s.writeSettings(w)
}

func (s *Service) saveSettings(w http.ResponseWriter, r *http.Request) {
	var next Settings
	if decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &next) != nil {
		http.Error(w, "invalid settings", 400)
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	current := s.currentSettings()
	if next.Qbit != nil && next.Qbit.Password == "" && current.Qbit != nil {
		next.Qbit.Password = current.Qbit.Password
	}
	if err := next.validate(); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := s.replaceQbit(next.Qbit, current.Qbit); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	if writePrivate(settingsPath(s.store.Dir), next) != nil {
		if err := s.replaceQbit(current.Qbit, next.Qbit); err != nil {
			log.Print(err)
		}
		http.Error(w, "cannot save settings", 500)
		return
	}
	s.mu.Lock()
	s.saved = true
	s.setSettings(next)
	s.mu.Unlock()
	if next.UploadRate == 0 {
		if err := s.stopAllSeeding(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	s.writeSettings(w)
}

func (s *Service) replaceQbit(next, current *QbitConfig) error {
	if reflect.DeepEqual(next, current) && (next == nil || s.qbitServer != nil) {
		return nil
	}
	err := s.startQbit(next)
	if err != nil {
		if restore := s.startQbit(current); restore != nil {
			log.Print(restore)
		}
	}
	return err
}

func (s *Service) startQbit(config *QbitConfig) error {
	if s.qbitServer != nil {
		s.qbitServer.Close()
		s.qbitServer = nil
	}
	if config == nil {
		return nil
	}
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		return errors.New("cannot listen on the qBittorrent API address")
	}
	server := newServer(s.QbitHandler(config))
	s.qbitServer = server
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			s.fail(errors.New("qBittorrent API failed"))
		}
	}()
	log.Print("qBittorrent API ready")
	return nil
}

func (s *Service) retryQbit(ctx context.Context) {
	ticker := time.NewTicker(qbitRetryDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.settingsMu.Lock()
		if config := s.currentSettings().Qbit; config != nil && s.qbitServer == nil && ctx.Err() == nil {
			if err := s.startQbit(config); err != nil {
				log.Print(err)
			}
		}
		s.settingsMu.Unlock()
	}
}

func (s *Service) stopQbit(ctx context.Context) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.qbitServer != nil {
		s.qbitServer.Shutdown(ctx)
		s.qbitServer = nil
	}
}

func (s *Service) connectDrive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Client string `json:"client"`
	}
	if decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &req) != nil {
		http.Error(w, "invalid connection request", 400)
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	var flow *auth.Flow
	if credential, connected := s.drive.Credential(); req.Client == "" && connected {
		flow = auth.Restart(credential)
	} else {
		var err error
		if flow, err = auth.Start([]byte(req.Client)); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
	}
	s.flow, s.flowExpires = flow, time.Now().Add(flowLifetime)
	writeJSON(w, 200, map[string]string{"url": flow.URL()})
}

func (s *Service) finishDrive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address string `json:"address"`
	}
	if decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &req) != nil {
		http.Error(w, "invalid connection request", 400)
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.flow == nil || time.Now().After(s.flowExpires) {
		s.flow = nil
		http.Error(w, "the Google sign-in expired; start it again", 409)
		return
	}
	code, err := s.flow.Code(req.Address)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.mu.Lock()
	busy := len(s.active) > 0
	s.connecting = !busy
	s.mu.Unlock()
	if busy {
		http.Error(w, "pause the running transfers before you connect Google Drive", 409)
		return
	}
	defer func() {
		s.mu.Lock()
		s.connecting = false
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	flow := s.flow
	s.flow = nil
	credential, err := flow.Exchange(ctx, code)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err = drive.CheckAccess(ctx, credential); err != nil {
		http.Error(w, "Google signed in, but Drive access failed: "+err.Error(), 400)
		return
	}
	if writePrivate(CredentialPath(s.store.Dir), credential) != nil {
		http.Error(w, "cannot save the Google connection", 500)
		return
	}
	s.drive.Connect(credential)
	s.writeSettings(w)
}
