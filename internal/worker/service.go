// Package worker runs up to three queued jobs at a time and serves the control API
// on a local Unix socket.
package worker

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/kacigaya/torrent-drive/internal/auth"
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
	"golang.org/x/time/rate"
)

// Submission adds one job. Give exactly one of Magnet or Torrent.
type Submission struct {
	PublicDiscovery bool   `json:"public_discovery,omitempty"`
	PeerUpload      bool   `json:"peer_upload,omitempty"`
	ChooseFiles     bool   `json:"choose_files,omitempty"`
	Folder          string `json:"folder"`
	Magnet          string `json:"magnet,omitempty"`
	Torrent         []byte `json:"torrent,omitempty"`
	Category        string `json:"-"`
	Paused          bool   `json:"-"`
}

var (
	errOtherCategory = errors.New("torrent is already queued in another category")
	errJobNotFound   = errors.New("job not found")
)

// QbitImport copies an existing qBittorrent torrent into a new job.
type QbitImport struct {
	Hash   string `json:"hash"`
	Folder string `json:"folder"`
}

type Service struct {
	store   jobs.Store
	drive   *drive.Client
	seeds   *seeds
	uploads *rate.Limiter
	fail    func(error)
	// settingsMu guards qbitServer and the pending Google sign-in, and serializes changes to settings.
	settingsMu  sync.Mutex
	qbitServer  *http.Server
	flow        *auth.Flow
	flowExpires time.Time
	seedMu      sync.Mutex
	// mu guards the store and every field below. active maps running job IDs to their cancel functions.
	mu         sync.Mutex
	active     map[string]context.CancelFunc
	settings   Settings
	saved      bool
	connecting bool
	downloads  map[string]*rate.Limiter
	sharing    map[string]*torrent.Torrent
}

func New(stateDir string, d *drive.Client) *Service {
	return &Service{
		store: jobs.Store{Dir: stateDir}, drive: d, seeds: newSeeds(d), uploads: rate.NewLimiter(0, 64<<10), fail: func(error) {},
		active: map[string]context.CancelFunc{}, downloads: map[string]*rate.Limiter{}, sharing: map[string]*torrent.Torrent{},
		settings: Settings{DownloadRate: MaxRate, Transfers: maxTransfers},
	}
}

func (s *Service) save(j *jobs.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Save(j)
}

func (s *Service) Submit(req Submission) (*jobs.Job, error) {
	if !ValidFolder(req.Folder) {
		return nil, errors.New("provide a Google Drive folder ID")
	}
	if req.PeerUpload && s.currentSettings().UploadRate == 0 {
		return nil, errors.New("peer uploads are off; set an upload limit above 0 in the dashboard settings")
	}
	if (req.Magnet == "") == (len(req.Torrent) == 0) {
		return nil, errors.New("provide one magnet link or torrent file")
	}
	var spec *torrent.TorrentSpec
	var files []drive.Transfer
	name := ""
	if req.Magnet != "" {
		if len(req.Magnet) > 16384 {
			return nil, errors.New("magnet link exceeds 16 KiB")
		}
		var err error
		if spec, err = torrent.TorrentSpecFromMagnetUri(req.Magnet); err != nil {
			return nil, errors.New("invalid magnet link")
		}
		if !swarm.HasTrackers(spec) && !req.PublicDiscovery {
			return nil, errors.New("magnet requires a tracker; use --public-discovery only for a public DHT-only magnet")
		}
	} else {
		mi, err := swarm.ReadMetainfo(req.Torrent)
		if err != nil {
			return nil, err
		}
		if spec, err = torrent.TorrentSpecFromMetaInfoErr(mi); err != nil {
			return nil, errors.New("invalid torrent specification")
		}
		if req.ChooseFiles {
			info, err := mi.UnmarshalInfo()
			if err != nil {
				return nil, errors.New("invalid torrent info")
			}
			if files, err = listFiles(&info); err != nil {
				return nil, err
			}
			name = info.BestName()
		}
	}
	hash := spec.InfoHash.HexString()
	if spec.InfoHash.IsZero() {
		hash = spec.InfoHashV2.Value.HexString()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.store.List()
	if err != nil {
		return nil, err
	}
	if req.Category != "" {
		for _, j := range list {
			if j.Hash == hash && j.Category == req.Category {
				return j, nil
			}
			if j.Hash == hash && j.Category != "" {
				return nil, errOtherCategory
			}
		}
	}
	unfinished, position := 0, 0
	for _, j := range list {
		position = max(position, j.Position)
		if j.Status != jobs.Complete {
			unfinished++
		}
	}
	if unfinished >= jobs.MaxJobs {
		return nil, errors.New("queue holds 16 unfinished jobs; wait for one to finish or clear one first")
	}
	// Reserve room for the manifest to grow as files and checkpoints are added.
	if err = s.store.CheckSpace(int64(len(req.Torrent)) + 16<<20); err != nil {
		return nil, err
	}
	j := &jobs.Job{ID: jobs.NewID(), Folder: req.Folder, Magnet: req.Magnet, PublicDiscovery: req.PublicDiscovery, PeerUpload: req.PeerUpload, ChooseFiles: req.ChooseFiles, Name: name, Files: files, Position: position + 1, Status: jobs.Queued, Created: time.Now().UTC(), Hash: hash, Category: req.Category}
	if req.Paused || len(files) > 1 {
		j.Status = jobs.Paused
	}
	if len(req.Torrent) > 0 {
		if err = s.store.SaveTorrent(j.ID, req.Torrent); err != nil {
			return nil, err
		}
	}
	if err = s.store.Save(j); err != nil {
		return nil, err
	}
	return j, nil
}

// Serve runs the worker and the control socket until ctx ends or the worker
// stops. It returns swarm.ErrRecycleClient when the process should restart.
func (s *Service) Serve(ctx context.Context, socket string) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if err := requireNoSwap(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.store.Dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(s.store.Dir, "worker.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another worker holds this state directory")
	}
	if _, err = os.Lstat(socket); err == nil {
		if err = os.Remove(socket); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(socket)
	if err = os.Chmod(socket, 0660); err != nil {
		return err
	}
	defer func() {
		s.countSeeding()
		s.seeds.close()
	}()
	go s.resumeSeeding(ctx)
	go s.watchSeeding(ctx)
	server := newServer(s.Handler())
	done := make(chan error, 2)
	s.fail = func(err error) {
		done <- err
		stop()
	}
	s.settingsMu.Lock()
	s.mu.Lock()
	config, saved := s.settings.Qbit, s.saved
	s.mu.Unlock()
	err = s.startQbit(config)
	s.settingsMu.Unlock()
	if err != nil {
		if !saved {
			return err
		}
		log.Print(err)
	}
	go s.retryQbit(ctx)
	go func() {
		err := s.loop(ctx)
		done <- err
		if err != nil {
			stop()
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(shutdown)
		s.stopQbit(shutdown)
	}()
	log.Print("control socket ready; torrent payload storage is RAM only")
	if err = server.Serve(listener); errors.Is(err, http.ErrServerClosed) {
		return <-done
	}
	return errors.New("control socket failed")
}

func newServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
}

func (s *Service) resumeSeeding(ctx context.Context) {
	s.mu.Lock()
	list, err := s.store.List()
	s.mu.Unlock()
	if err != nil {
		return
	}
	for _, j := range list {
		if !j.Seeding || ctx.Err() != nil {
			continue
		}
		if err = s.startSeeding(ctx, j.ID); err != nil {
			log.Printf("job %s: seeding stopped: %v", j.ID, err)
			s.mu.Lock()
			if current, _ := s.store.Find(j.ID); current != nil {
				current.Seeding, current.Error = false, "Seeding stopped: "+err.Error()
				s.store.Save(current)
			}
			s.mu.Unlock()
		}
	}
}

func (s *Service) startSeeding(ctx context.Context, id string) error {
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
	if s.currentSettings().UploadRate == 0 {
		return errors.New("peer uploads are off; set an upload limit above 0 in the dashboard settings")
	}
	s.mu.Lock()
	j, err := s.store.Find(id)
	var metadata []byte
	if err == nil && j != nil {
		metadata, err = s.store.Torrent(id)
	}
	s.mu.Unlock()
	if err != nil || j == nil {
		return errors.New("job metadata is missing")
	}
	if j.Status != jobs.Complete {
		return errors.New("only finished transfers can seed")
	}
	if ratioReached(j, s.currentSettings().SeedRatio) {
		return errors.New("this transfer reached the ratio limit; raise the limit in the dashboard settings to seed it again")
	}
	if err = s.seeds.start(ctx, j, metadata, s.uploads); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, err = s.store.Find(id); err != nil || j == nil {
		s.seeds.stop(id)
		return errors.New("job was removed")
	}
	j.Seeding, j.Error = true, ""
	if s.store.Save(j) != nil {
		s.seeds.stop(id)
		return errors.New("cannot save job metadata")
	}
	return nil
}

func (s *Service) stopSeeding(id string) error {
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
	sent := s.seeds.take(id)
	s.seeds.stop(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.store.Find(id)
	if err != nil || j == nil {
		return errJobNotFound
	}
	j.Seeding = false
	j.Seeded += sent
	if s.store.Save(j) != nil {
		return errors.New("cannot save job metadata")
	}
	return nil
}

func ratioReached(j *jobs.Job, limit float64) bool {
	return limit > 0 && float64(j.Seeded) >= limit*float64(j.View().Total)
}

func (s *Service) watchSeeding(ctx context.Context) {
	ticker := time.NewTicker(seedCheckDelay)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.countSeeding()
		}
	}
}

func (s *Service) countSeeding() {
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.store.List()
	if err != nil {
		return
	}
	for _, j := range list {
		if !j.Seeding {
			continue
		}
		sent := s.seeds.take(j.ID)
		j.Seeded += sent
		reached := ratioReached(j, s.settings.SeedRatio)
		if reached {
			s.seeds.stop(j.ID)
			j.Seeding = false
		}
		if (reached || sent > 0) && s.store.Save(j) != nil {
			s.seeds.mu.Lock()
			s.seeds.counted[j.ID] -= sent
			s.seeds.mu.Unlock()
			log.Printf("job %s: cannot save the seeded bytes", j.ID)
		}
	}
}

func (s *Service) stopAllSeeding() error {
	s.mu.Lock()
	list, err := s.store.List()
	s.mu.Unlock()
	if err != nil {
		return errors.New("cannot read job metadata")
	}
	for _, j := range list {
		if seeding, _ := s.seeds.status(j.ID); !seeding && !j.Seeding {
			continue
		}
		if err = s.stopSeeding(j.ID); err != nil && !errors.Is(err, errJobNotFound) {
			return err
		}
	}
	return nil
}

// UseVPNDNS sends all name lookups to the DNS server of a VPN namespace,
// such as Gluetun on 127.0.0.1:53.
func UseVPNDNS() {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "udp", "127.0.0.1:53")
	}}
}

// requireNoSwap refuses to start if payload pages could reach a swap device.
func requireNoSwap() error {
	b, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return err
	}
	if len(strings.Fields(string(b))) <= 5 {
		return nil
	}
	cg, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(cg), "\n") {
		if strings.HasPrefix(line, "0::/") {
			v, err := os.ReadFile("/sys/fs/cgroup/" + strings.TrimPrefix(line, "0::/") + "/memory.swap.max")
			if err == nil && strings.TrimSpace(string(v)) == "0" {
				return nil
			}
		}
	}
	return errors.New("swap is enabled; disable swap or use a cgroup with memory.swap.max=0")
}
