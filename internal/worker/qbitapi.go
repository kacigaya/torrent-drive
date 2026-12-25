package worker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
)

const (
	qbitMountDelay  = 2 * time.Minute
	qbitUnknownETA  = 8640000
	qbitMinPassword = 16
)

type QbitCategory struct {
	Folder string `json:"folder"`
	Path   string `json:"path"`
}

type QbitConfig struct {
	Listen     string                  `json:"listen"`
	Username   string                  `json:"username"`
	Password   string                  `json:"password"`
	Categories map[string]QbitCategory `json:"categories"`
}

func LoadQbitConfig(name string) (*QbitConfig, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, errors.New("cannot read the qBittorrent API config")
	}
	var c QbitConfig
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil {
		return nil, errors.New("invalid qBittorrent API config JSON")
	}
	return &c, c.validate()
}

func (c *QbitConfig) validate() error {
	if host, port, err := net.SplitHostPort(c.Listen); err != nil || net.ParseIP(host) == nil || port == "" {
		return errors.New("qBittorrent API listen must be an IP address and port")
	}
	if c.Username == "" || len(c.Password) < qbitMinPassword {
		return errors.New("qBittorrent API needs a username and a password of at least 16 characters")
	}
	if len(c.Categories) == 0 {
		return errors.New("qBittorrent API needs at least one category")
	}
	for name, category := range c.Categories {
		if name == "" || !ValidFolder(category.Folder) || !path.IsAbs(category.Path) || path.Clean(category.Path) != category.Path || category.Path == "/" {
			return errors.New("each qBittorrent API category needs a name, a Drive folder ID, and a clean absolute path")
		}
	}
	return nil
}

type qbitTorrent struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Size        int64   `json:"size"`
	Progress    float64 `json:"progress"`
	ETA         int64   `json:"eta"`
	State       string  `json:"state"`
	Category    string  `json:"category"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	Ratio       float64 `json:"ratio"`
	RatioLimit  float64 `json:"ratio_limit"`
	SeedingTime int64   `json:"seeding_time"`
}

type qbitFile struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
}

func qbitState(j *jobs.Job, now time.Time) string {
	switch j.Status {
	case jobs.Queued:
		return "queuedDL"
	case jobs.Running:
		return "downloading"
	case jobs.RetryWait:
		return "stalledDL"
	case jobs.Paused:
		return "stoppedDL"
	case jobs.Complete:
		if now.Sub(j.Finished) < qbitMountDelay {
			return "moving"
		}
		return "stoppedUP"
	default:
		return "error"
	}
}

func qbitProgress(uploaded, size int64) float64 {
	if size == 0 {
		return 0
	}
	return float64(uploaded) / float64(size)
}

func (c *QbitConfig) torrent(j *jobs.Job, now time.Time) qbitTorrent {
	view, savePath := j.View(), c.Categories[j.Category].Path
	t := qbitTorrent{Hash: j.Hash, Name: view.Name, Size: view.Total, Progress: qbitProgress(view.Uploaded, view.Total), ETA: qbitUnknownETA, State: qbitState(j, now), Category: j.Category, SavePath: savePath, ContentPath: savePath}
	if t.Name == "" {
		t.Name = j.Hash
	}
	if len(j.Files) > 0 {
		root, _, _ := strings.Cut(j.Files[0].Path, "/")
		t.ContentPath = path.Join(savePath, root)
	}
	return t
}

func (s qbitAPI) qbitJobs() ([]*jobs.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.store.List()
	if err != nil {
		return nil, err
	}
	var found []*jobs.Job
	for _, j := range list {
		if _, ok := s.config.Categories[j.Category]; ok {
			found = append(found, j)
		}
	}
	return found, nil
}

func (s qbitAPI) qbitJob(w http.ResponseWriter, hash string) *jobs.Job {
	list, err := s.qbitJobs()
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return nil
	}
	for _, j := range list {
		if strings.EqualFold(j.Hash, hash) {
			return j
		}
	}
	http.Error(w, "torrent not found", 404)
	return nil
}

type qbitAPI struct {
	*Service
	config *QbitConfig
}

func (service *Service) QbitHandler(config *QbitConfig) http.Handler {
	s := qbitAPI{service, config}
	session := rand.Text()
	mux := http.NewServeMux()
	text := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }
	}
	mux.HandleFunc("GET /api/v2/app/version", text("v5.0.0"))
	mux.HandleFunc("GET /api/v2/app/webapiVersion", text("2.11.0"))
	mux.HandleFunc("GET /api/v2/app/preferences", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"save_path": "", "dht": false, "queueing_enabled": false, "max_ratio_enabled": false, "max_ratio_act": 0, "max_seeding_time_enabled": false})
	})
	mux.HandleFunc("GET /api/v2/torrents/categories", s.qbitCategories)
	mux.HandleFunc("GET /api/v2/torrents/info", s.qbitInfo)
	mux.HandleFunc("GET /api/v2/torrents/properties", s.qbitProperties)
	mux.HandleFunc("GET /api/v2/torrents/files", s.qbitFiles)
	mux.HandleFunc("POST /api/v2/torrents/add", s.qbitAdd)
	mux.HandleFunc("POST /api/v2/torrents/delete", s.qbitDelete)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v2/auth/login" {
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			user := subtle.ConstantTimeCompare([]byte(r.PostFormValue("username")), []byte(s.config.Username))
			password := subtle.ConstantTimeCompare([]byte(r.PostFormValue("password")), []byte(s.config.Password))
			if user&password != 1 {
				io.WriteString(w, "Fails.")
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			io.WriteString(w, "Ok.")
			return
		}
		cookie, err := r.Cookie("SID")
		if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(session)) != 1 {
			http.Error(w, "Forbidden", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s qbitAPI) qbitCategories(w http.ResponseWriter, _ *http.Request) {
	categories := map[string]map[string]string{}
	for name, category := range s.config.Categories {
		categories[name] = map[string]string{"name": name, "savePath": category.Path}
	}
	writeJSON(w, 200, categories)
}

func (s qbitAPI) qbitInfo(w http.ResponseWriter, r *http.Request) {
	list, err := s.qbitJobs()
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return
	}
	category, now := r.URL.Query().Get("category"), time.Now()
	torrents := []qbitTorrent{}
	for _, j := range list {
		if category == "" || j.Category == category {
			torrents = append(torrents, s.config.torrent(j, now))
		}
	}
	writeJSON(w, 200, torrents)
}

func (s qbitAPI) qbitProperties(w http.ResponseWriter, r *http.Request) {
	if j := s.qbitJob(w, r.URL.Query().Get("hash")); j != nil {
		writeJSON(w, 200, map[string]any{"hash": j.Hash, "save_path": s.config.Categories[j.Category].Path, "seeding_time": 0})
	}
}

func (s qbitAPI) qbitFiles(w http.ResponseWriter, r *http.Request) {
	if j := s.qbitJob(w, r.URL.Query().Get("hash")); j != nil {
		files := []qbitFile{}
		for _, f := range j.Files {
			files = append(files, qbitFile{f.Path, f.Size, qbitProgress(f.Uploaded, f.Size)})
		}
		writeJSON(w, 200, files)
	}
}

func (s qbitAPI) qbitAdd(w http.ResponseWriter, r *http.Request) {
	const limit = swarm.MaxMetadata + 1<<20
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseMultipartForm(limit); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		http.Error(w, "invalid form or torrent too large", 400)
		return
	}
	category, ok := s.config.Categories[r.PostFormValue("category")]
	if !ok {
		http.Error(w, "unknown category", 409)
		return
	}
	paused, _ := strconv.ParseBool(r.PostFormValue("stopped"))
	req := Submission{Folder: category.Folder, Magnet: strings.TrimSpace(r.PostFormValue("urls")), Category: r.PostFormValue("category"), Paused: paused}
	if file, _, err := r.FormFile("torrents"); err == nil {
		req.Torrent, err = io.ReadAll(file)
		file.Close()
		if err != nil {
			http.Error(w, "cannot read torrent", 400)
			return
		}
	}
	_, err := s.Submit(req)
	switch {
	case errors.Is(err, errOtherCategory):
		http.Error(w, err.Error(), 409)
	case err != nil:
		log.Printf("qBittorrent API: torrent rejected: %v", err)
		io.WriteString(w, "Fails.")
	default:
		io.WriteString(w, "Ok.")
	}
}

func (s qbitAPI) qbitDelete(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	j := s.qbitJob(w, r.PostFormValue("hashes"))
	if j == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	remove := s.stopAndRemove
	if j.Status == jobs.Complete {
		remove = s.keepImported
	}
	if err := remove(ctx, j.ID); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

func (s *Service) keepImported(ctx context.Context, id string) error {
	s.mu.Lock()
	j, err := s.store.Find(id)
	s.mu.Unlock()
	if err != nil {
		return errors.New("cannot read job metadata")
	}
	if j == nil {
		return nil
	}
	folder := j.Folder
	if files := slices.DeleteFunc(slices.Clone(j.Files), func(f drive.Transfer) bool { return f.Skip }); len(files) > 0 {
		main := slices.MaxFunc(files, func(a, b drive.Transfer) int { return cmp.Compare(a.Size, b.Size) })
		if file, exists, err := s.drive.Get(ctx, main.ID); err == nil && exists && len(file.Parents) > 0 {
			folder = file.Parents[0]
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, err = s.store.Find(id); err != nil {
		return errors.New("cannot read job metadata")
	}
	if j == nil {
		return nil
	}
	j.Category, j.Folder = "", folder
	if s.store.Save(j) != nil {
		return errors.New("cannot save job metadata")
	}
	return nil
}

func (s *Service) stopAndRemove(ctx context.Context, id string) error {
	for {
		s.mu.Lock()
		cancel := s.active[id]
		if cancel == nil {
			defer s.mu.Unlock()
			s.seeds.stop(id)
			if err := s.store.Remove(id); err != nil && !errors.Is(err, os.ErrNotExist) {
				return errors.New("cannot remove job metadata")
			}
			return nil
		}
		cancel()
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return errors.New("the transfer did not stop in time")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
