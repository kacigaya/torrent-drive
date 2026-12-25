package worker

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Handler serves the control API. It trusts its caller: only the CLI and the
// dashboard gateway can reach the Unix socket.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jobs", s.listJobs)
	mux.HandleFunc("POST /jobs", s.submitJob)
	mux.HandleFunc("POST /jobs/clear-completed", s.clearCompleted)
	mux.HandleFunc("POST /jobs/{id}/{action}", s.jobAction)
	mux.HandleFunc("POST /jobs/{id}/seed", s.seedJob)
	mux.HandleFunc("POST /jobs/{id}/unseed", s.unseedJob)
	mux.HandleFunc("GET /jobs/{id}/files", s.showFiles)
	mux.HandleFunc("POST /jobs/{id}/files", s.selectFiles)
	mux.HandleFunc("GET /folders", s.listFolders)
	mux.HandleFunc("GET /settings", s.showSettings)
	mux.HandleFunc("POST /settings", s.saveSettings)
	mux.HandleFunc("POST /drive/connect", s.connectDrive)
	mux.HandleFunc("POST /drive/finish", s.finishDrive)
	mux.HandleFunc("POST /import-qbittorrent", s.importQbit)
	return mux
}

func (s *Service) listJobs(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	list, err := s.store.List()
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return
	}
	views := make([]jobs.View, 0, len(list))
	for _, j := range list {
		v := j.View()
		seeding, sent := s.seeds.status(j.ID)
		v.Seeding = seeding
		v.Seeded += sent
		views = append(views, v)
	}
	writeJSON(w, 200, views)
}

func (s *Service) submitJob(w http.ResponseWriter, r *http.Request) {
	var req Submission
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<20))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		http.Error(w, "invalid submission JSON or metadata too large", 400)
		return
	}
	var trailing json.RawMessage
	if decoder.Decode(&trailing) != io.EOF {
		http.Error(w, "submission must contain one JSON object", 400)
		return
	}
	j, err := s.Submit(req)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, 201, j.View())
}

func (s *Service) clearCompleted(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.store.List()
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return
	}
	for _, j := range list {
		if j.Status == jobs.Complete && s.active[j.ID] == nil {
			s.seeds.stop(j.ID)
			if s.store.Remove(j.ID) != nil {
				http.Error(w, "cannot remove job metadata", 500)
				return
			}
		}
	}
	w.WriteHeader(204)
}

// jobAction handles pause, retry, up, down, and clear for one job. Clear removes any job that is not active.
func (s *Service) jobAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.store.Find(id)
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return
	}
	if j == nil {
		http.Error(w, "job not found", 404)
		return
	}
	if cancel := s.active[id]; cancel != nil {
		if action != "pause" {
			http.Error(w, "job is active", 409)
			return
		}
		// The run loop sees the cancelled context and saves the job as paused.
		cancel()
		w.WriteHeader(202)
		return
	}
	switch action {
	case "clear":
		s.seeds.stop(j.ID)
		if s.store.Remove(j.ID) != nil {
			http.Error(w, "cannot remove job metadata", 500)
			return
		}
		w.WriteHeader(204)
		return
	case "retry", "pause":
		if j.Status == jobs.Complete {
			http.Error(w, "job already complete", 409)
			return
		}
		if action == "pause" {
			j.Status = jobs.Paused
		} else {
			j.Status, j.Attempts, j.Error, j.RetryAt = jobs.Queued, 0, "", time.Time{}
			if len(j.Files) > 0 {
				j.ChooseFiles = false
			}
		}
	case "up", "down":
		if j.Status == jobs.Complete {
			http.Error(w, "job already complete", 409)
			return
		}
		step := 1
		if action == "up" {
			step = -1
		}
		if s.move(id, step) != nil {
			http.Error(w, "cannot save the queue order", 500)
			return
		}
		w.WriteHeader(204)
		return
	default:
		http.Error(w, "unknown job action", 404)
		return
	}
	if s.store.Save(j) != nil {
		http.Error(w, "cannot save job metadata", 500)
		return
	}
	w.WriteHeader(204)
}

func (s *Service) move(id string, step int) error {
	list, err := s.store.List()
	if err != nil {
		return err
	}
	last := 0
	for _, j := range list {
		last = max(last, j.Position)
	}
	waiting := slices.DeleteFunc(list, func(j *jobs.Job) bool { return j.Status == jobs.Complete || s.active[j.ID] != nil })
	from := slices.IndexFunc(waiting, func(j *jobs.Job) bool { return j.ID == id })
	to := from + step
	if to < 0 || to >= len(waiting) {
		return nil
	}
	waiting[from], waiting[to] = waiting[to], waiting[from]
	for i, j := range waiting {
		j.Position = last + 1 + i
		if err = s.store.Save(j); err != nil {
			return err
		}
	}
	return nil
}

type fileView struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Selected bool   `json:"selected"`
	Verified bool   `json:"verified"`
}

func (s *Service) showFiles(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j, err := s.store.Find(r.PathValue("id"))
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "cannot read job metadata", 500)
		return
	}
	if j == nil {
		http.Error(w, errJobNotFound.Error(), 404)
		return
	}
	files := make([]fileView, 0, len(j.Files))
	for _, f := range j.Files {
		files = append(files, fileView{f.Path, f.Size, !f.Skip, f.Verified})
	}
	writeJSON(w, 200, files)
}

func (s *Service) selectFiles(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Selected []int `json:"selected"`
	}
	if decodeStrict(http.MaxBytesReader(w, r.Body, 64<<10), &req) != nil {
		http.Error(w, "invalid file selection", 400)
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.store.Find(id)
	switch {
	case err != nil:
		http.Error(w, "cannot read job metadata", 500)
		return
	case j == nil:
		http.Error(w, errJobNotFound.Error(), 404)
		return
	case s.active[id] != nil:
		http.Error(w, "pause the transfer before you change its files", 409)
		return
	case j.Status == jobs.Complete:
		http.Error(w, "job already complete", 409)
		return
	case len(j.Files) == 0:
		http.Error(w, "the file list is not known yet", 409)
		return
	case len(req.Selected) == 0:
		http.Error(w, "select at least one file", 400)
		return
	}
	for i := range j.Files {
		j.Files[i].Skip = !j.Files[i].Verified
	}
	for _, i := range req.Selected {
		if i < 0 || i >= len(j.Files) {
			http.Error(w, "unknown file in the selection", 400)
			return
		}
		j.Files[i].Skip = false
	}
	if j.Choosing() {
		j.Status = jobs.Queued
	}
	j.ChooseFiles = false
	if s.store.Save(j) != nil {
		http.Error(w, "cannot save job metadata", 500)
		return
	}
	w.WriteHeader(204)
}

func (s *Service) seedJob(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if err := s.startSeeding(ctx, r.PathValue("id")); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	w.WriteHeader(204)
}

func (s *Service) unseedJob(w http.ResponseWriter, r *http.Request) {
	switch err := s.stopSeeding(r.PathValue("id")); {
	case errors.Is(err, errJobNotFound):
		http.Error(w, err.Error(), 404)
	case err != nil:
		http.Error(w, err.Error(), 500)
	default:
		w.WriteHeader(204)
	}
}

func (s *Service) listFolders(w http.ResponseWriter, r *http.Request) {
	b, err := s.drive.Folders(r.Context(), r.URL.Query().Get("parent"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (s *Service) importQbit(w http.ResponseWriter, r *http.Request) {
	var req QbitImport
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		http.Error(w, "invalid import request", 400)
		return
	}
	b, err := exportQbit(r.Context(), req.Hash)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	j, err := s.Submit(Submission{Folder: req.Folder, Torrent: b})
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, 201, j.View())
}

// exportQbit reads a .torrent from qBittorrent's Web UI. It expects qBittorrent
// on 127.0.0.1:8080 in the same network namespace, with local auth bypass.
func exportQbit(ctx context.Context, hash string) ([]byte, error) {
	if _, err := hex.DecodeString(hash); err != nil || len(hash) != 40 && len(hash) != 64 {
		return nil, errors.New("invalid qBittorrent hash")
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8080/api/v2/torrents/export?hash="+hash, nil)
	if err != nil {
		return nil, err
	}
	r, err := client.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach qBittorrent inside VPN namespace")
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, errors.New("qBittorrent export failed; export the .torrent file in qBittorrent and submit it")
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, swarm.MaxMetadata+1))
	if err != nil {
		return nil, err
	}
	if _, err = swarm.ReadMetainfo(b); err != nil {
		return nil, err
	}
	return b, nil
}
