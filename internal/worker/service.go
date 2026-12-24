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
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
	"golang.org/x/time/rate"
)

// Submission adds one job. Give exactly one of Magnet or Torrent.
type Submission struct {
	PublicDiscovery bool   `json:"public_discovery,omitempty"`
	PeerUpload      bool   `json:"peer_upload,omitempty"`
	Folder          string `json:"folder"`
	Magnet          string `json:"magnet,omitempty"`
	Torrent         []byte `json:"torrent,omitempty"`
	Category        string `json:"-"`
	Paused          bool   `json:"-"`
}

var errOtherCategory = errors.New("torrent is already queued in another category")

// QbitImport copies an existing qBittorrent torrent into a new job.
type QbitImport struct {
	Hash   string `json:"hash"`
	Folder string `json:"folder"`
}

type Service struct {
	UploadRate int
	Qbit       *QbitConfig
	store      jobs.Store
	drive      *drive.Client
	seeds      *seeds
	uploads    *rate.Limiter
	seedMu     sync.Mutex
	// mu guards the store and active, which maps running job IDs to their cancel functions.
	mu     sync.Mutex
	active map[string]context.CancelFunc
}

func New(stateDir string, d *drive.Client) *Service {
	return &Service{store: jobs.Store{Dir: stateDir}, drive: d, seeds: newSeeds(d), active: map[string]context.CancelFunc{}}
}

func (s *Service) save(j *jobs.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store.Save(j)
}

func (s *Service) Submit(req Submission) (*jobs.Job, error) {
	if !drive.ValidID(req.Folder) || req.Folder == "root" {
		return nil, errors.New("provide a Google Drive folder ID")
	}
	if req.PeerUpload && s.UploadRate <= 0 {
		return nil, errors.New("peer uploads are off on this worker; start it with --upload-rate")
	}
	if (req.Magnet == "") == (len(req.Torrent) == 0) {
		return nil, errors.New("provide one magnet link or torrent file")
	}
	var spec *torrent.TorrentSpec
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
	unfinished := 0
	for _, j := range list {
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
	j := &jobs.Job{ID: jobs.NewID(), Folder: req.Folder, Magnet: req.Magnet, PublicDiscovery: req.PublicDiscovery, PeerUpload: req.PeerUpload, Status: jobs.Queued, Created: time.Now().UTC(), Hash: hash, Category: req.Category}
	if req.Paused {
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
	if s.UploadRate > 0 {
		s.uploads = rate.NewLimiter(rate.Limit(s.UploadRate<<10), 64<<10)
	}
	defer s.seeds.close()
	go s.resumeSeeding(ctx)
	server := newServer(s.Handler())
	servers := []*http.Server{server}
	done := make(chan error, 2)
	if s.Qbit != nil {
		qbitListener, err := net.Listen("tcp", s.Qbit.Listen)
		if err != nil {
			return errors.New("cannot listen on the qBittorrent API address")
		}
		qbitServer := newServer(s.QbitHandler())
		servers = append(servers, qbitServer)
		go func() {
			if err := qbitServer.Serve(qbitListener); !errors.Is(err, http.ErrServerClosed) {
				done <- errors.New("qBittorrent API failed")
				stop()
			}
		}()
		log.Print("qBittorrent API ready")
	}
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
		for _, server := range servers {
			server.Shutdown(shutdown)
		}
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
	if s.uploads == nil {
		return errors.New("peer uploads are off on this worker; start it with --upload-rate")
	}
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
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
