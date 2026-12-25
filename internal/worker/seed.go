package worker

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/swarm"
	"golang.org/x/time/rate"
)

const (
	maxSeeding  = 4
	seedBlock   = 1 << 20
	cacheBlocks = 16

	seedCheckDelay = 10 * time.Second
)

type seeds struct {
	drive    *drive.Client
	mu       sync.Mutex
	client   *torrent.Client
	torrents map[string]*torrent.Torrent
	counted  map[string]int64
	cache    blockCache
}

func newSeeds(d *drive.Client) *seeds {
	return &seeds{drive: d, torrents: map[string]*torrent.Torrent{}, counted: map[string]int64{}, cache: blockCache{data: map[blockKey][]byte{}, loading: map[blockKey]*blockLoad{}, reads: rate.NewLimiter(rate.Inf, 4)}}
}
func (s *seeds) start(ctx context.Context, j *jobs.Job, metadata []byte, limiter *rate.Limiter) error {
	s.mu.Lock()
	_, seeding := s.torrents[j.ID]
	count := len(s.torrents)
	s.mu.Unlock()
	if seeding {
		return nil
	}
	if count >= maxSeeding {
		return errors.New("4 transfers are already seeding; stop one first")
	}
	for _, f := range j.Files {
		if f.Skip {
			continue
		}
		file, exists, err := s.drive.Get(ctx, f.ID)
		if err != nil {
			return err
		}
		if !exists || file.Trashed || file.Size != strconv.FormatInt(f.Size, 10) || file.SHA256 != "" && file.SHA256 != f.SHA256 {
			return errors.New("a file of this transfer changed or left Google Drive")
		}
	}
	mi, err := swarm.ReadMetainfo(metadata)
	if err != nil {
		return err
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return errors.New("invalid torrent specification")
	}
	spec.Sources = nil
	spec.Webseeds = nil
	spec.DisallowDataDownload = true
	spec.DisableInitialPieceCheck = true
	spec.Storage = driveTorrent{s, j.Files}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, seeding = s.torrents[j.ID]; seeding {
		return nil
	}
	if len(s.torrents) >= maxSeeding {
		return errors.New("4 transfers are already seeding; stop one first")
	}
	if s.client == nil {
		config := swarm.NewClientConfig(swarm.NewStore())
		config.NoUpload = false
		config.Seed = true
		config.UploadRateLimiter = limiter
		config.EstablishedConnsPerTorrent = 8
		config.MaxAllocPeerRequestDataPerConn = 256 << 10
		if s.client, err = torrent.NewClient(config); err != nil {
			return errors.New("cannot start seeding torrent client")
		}
	}
	t, err := swarm.Add(ctx, s.client, spec)
	if err != nil {
		return err
	}
	s.torrents[j.ID] = t
	return nil
}

func (s *seeds) stop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.torrents[id]; t != nil {
		t.Drop()
		delete(s.torrents, id)
		delete(s.counted, id)
	}
}
func (s *seeds) status(id string) (bool, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.torrents[id]
	if t == nil {
		return false, 0
	}
	stats := t.Stats()
	return true, stats.BytesWrittenData.Int64() - s.counted[id]
}

func (s *seeds) take(id string) int64 {
	_, sent := s.status(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counted[id] += sent
	return sent
}

func (s *seeds) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		s.client.Close()
		s.client = nil
	}
	clear(s.torrents)
	clear(s.counted)
}
func (s *seeds) read(files []drive.Transfer, b []byte, off int64) error {
	clear(b)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	end := off + int64(len(b))
	for _, f := range files {
		from, to := max(off, f.Start), min(end, f.Start+f.Size)
		for from < to {
			block := (from - f.Start) / seedBlock
			data, err := s.cache.get(ctx, s.drive, f, block)
			if err != nil {
				return err
			}
			within := from - f.Start - block*seedBlock
			n := copy(b[from-off:to-off], data[within:])
			from += int64(n)
		}
	}
	return nil
}

type driveTorrent struct {
	s     *seeds
	files []drive.Transfer
}

func (d driveTorrent) OpenTorrent(_ context.Context, info *metainfo.Info, _ metainfo.Hash) (storage.TorrentImpl, error) {
	missing := make([]bool, info.NumPieces())
	for _, f := range d.files {
		if f.Skip && f.Size > 0 {
			first, end := swarm.PieceRange(info, f.Start, f.Size)
			for i := first; i < end; i++ {
				missing[i] = true
			}
		}
	}
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return drivePiece{d, p.Offset(), p.Length(), !missing[p.Index()]}
		},
		Close: func() error { return nil },
	}, nil
}

type drivePiece struct {
	d      driveTorrent
	offset int64
	length int64
	stored bool
}

func (p drivePiece) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 || off >= p.length {
		return 0, io.EOF
	}
	n := min(int64(len(b)), p.length-off)
	if err := p.d.s.read(p.d.files, b[:n], p.offset+off); err != nil {
		return 0, err
	}
	if n < int64(len(b)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

func (drivePiece) WriteAt([]byte, int64) (int, error) { return 0, errors.New("seeding is read-only") }
func (drivePiece) MarkComplete() error                { return nil }
func (drivePiece) MarkNotComplete() error             { return nil }
func (p drivePiece) Completion() storage.Completion {
	return storage.Completion{Ok: true, Complete: p.stored}
}

type blockKey struct {
	id    string
	block int64
}
type blockCache struct {
	mu      sync.Mutex
	order   []blockKey
	data    map[blockKey][]byte
	loading map[blockKey]*blockLoad
	reads   *rate.Limiter
}

type blockLoad struct {
	done chan struct{}
	data []byte
	err  error
}

func (c *blockCache) get(ctx context.Context, d *drive.Client, f drive.Transfer, block int64) ([]byte, error) {
	key := blockKey{f.ID, block}
	c.mu.Lock()
	if data, ok := c.data[key]; ok {
		c.touch(key)
		c.mu.Unlock()
		return data, nil
	}
	if load, ok := c.loading[key]; ok {
		c.mu.Unlock()
		select {
		case <-load.done:
			return load.data, load.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	load := &blockLoad{done: make(chan struct{})}
	c.loading[key] = load
	c.mu.Unlock()
	if load.err = c.reads.Wait(ctx); load.err == nil {
		load.data = make([]byte, min(seedBlock, f.Size-block*seedBlock))
		load.err = d.ReadRange(ctx, f.ID, block*seedBlock, load.data)
	}
	if load.err != nil {
		load.data = nil
	}
	c.mu.Lock()
	delete(c.loading, key)
	if load.err == nil {
		c.order = append(c.order, key)
		if len(c.order) > cacheBlocks {
			delete(c.data, c.order[0])
			c.order = c.order[1:]
		}
		c.data[key] = load.data
	}
	c.mu.Unlock()
	close(load.done)
	return load.data, load.err
}

func (c *blockCache) touch(key blockKey) {
	for i, k := range c.order {
		if k == key {
			c.order = append(append(c.order[:i:i], c.order[i+1:]...), key)
			return
		}
	}
}
