package swarm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// MaxPiece is the largest torrent piece, and so the largest payload buffer.
const MaxPiece = 64 << 20

var errInactivePiece = errors.New("piece is outside the RAM window")
var errRetiredPiece = errors.New("piece was evicted from the RAM window")

// Store is torrent storage that holds only the pieces of the current window in
// RAM. No disk path exists.
type Store struct {
	mu      sync.Mutex
	slots   map[int]*slot
	free    [][]byte
	retired int
	peak    int
}

// slot holds one piece. written stays true after the first block, because the
// library remembers received blocks even when the piece leaves the window.
type slot struct {
	data     []byte
	written  bool
	complete bool
}

// NewStore returns an empty RAM window.
func NewStore() *Store { return &Store{slots: map[int]*slot{}, retired: -1} }

func (s *Store) OpenTorrent(_ context.Context, info *metainfo.Info, _ metainfo.Hash) (storage.TorrentImpl, error) {
	if err := validateInfo(info); err != nil {
		return storage.TorrentImpl{}, err
	}
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl { return &piece{s: s, index: p.Index()} },
		Close: func() error { s.close(); return nil },
	}, nil
}

// begin adds a piece to the window. It reuses the buffer of a released piece.
func (s *Store) begin(index, size int) error {
	if size <= 0 || size > MaxPiece {
		return errors.New("piece exceeds the 64 MiB RAM limit")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var data []byte
	if last := len(s.free) - 1; last >= 0 {
		data, s.free = s.free[last], s.free[:last]
	}
	if cap(data) < size {
		data = make([]byte, size)
	} else {
		data = data[:size]
		clear(data)
	}
	s.slots[index] = &slot{data: data}
	held := 0
	for _, slot := range s.slots {
		held += cap(slot.data)
	}
	for _, data := range s.free {
		held += cap(data)
	}
	s.peak = max(s.peak, held)
	return nil
}

// release evicts a piece. With keepPartial, it keeps a piece that has blocks but
// is not verified, and reports false. If such a piece left and came back, the
// library would expect its old blocks, and the hash check would blame a peer.
// Pieces behind the reader need no such care, because uploads never return to one
// that they skipped.
func (s *Store) release(index int, keepPartial bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.slots[index]
	if slot == nil {
		return true
	}
	if keepPartial && slot.written && !slot.complete {
		return false
	}
	delete(s.slots, index)
	s.free = append(s.free, slot.data)
	s.retired = max(s.retired, index)
	return true
}

func (s *Store) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.slots {
		s.retired = max(s.retired, index)
	}
	clear(s.slots)
	s.free = nil
}

func (s *Store) copyVerified(index int, dst []byte, off int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.slots[index]
	if slot == nil || !slot.complete {
		return errors.New("piece has not passed torrent verification")
	}
	if off < 0 || off > int64(len(slot.data)) || int64(len(dst)) > int64(len(slot.data))-off {
		return io.ErrUnexpectedEOF
	}
	copy(dst, slot.data[off:off+int64(len(dst))])
	return nil
}

type piece struct {
	s     *Store
	index int
}

func (p *piece) ReadAt(b []byte, off int64) (int, error) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	slot := p.s.slots[p.index]
	if slot == nil || off < 0 || off >= int64(len(slot.data)) {
		return 0, io.EOF
	}
	n := copy(b, slot.data[off:])
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

func (p *piece) WriteAt(b []byte, off int64) (int, error) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	slot := p.s.slots[p.index]
	if slot == nil {
		kind := errInactivePiece
		if p.index <= p.s.retired {
			kind = errRetiredPiece
		}
		return 0, fmt.Errorf("%w: received %d, retired through %d", kind, p.index, p.s.retired)
	}
	if slot.complete {
		return 0, fmt.Errorf("%w: received %d after verification", errRetiredPiece, p.index)
	}
	if off < 0 || off > int64(len(slot.data)) || int64(len(b)) > int64(len(slot.data))-off {
		return 0, io.ErrShortWrite
	}
	slot.written = true
	return copy(slot.data[off:], b), nil
}

func (p *piece) MarkComplete() error {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	slot := p.s.slots[p.index]
	if slot == nil {
		return errInactivePiece
	}
	slot.complete = true
	return nil
}

func (p *piece) MarkNotComplete() error {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	if slot := p.s.slots[p.index]; slot != nil {
		slot.complete = false
	}
	return nil
}

func (p *piece) Completion() storage.Completion {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	slot := p.s.slots[p.index]
	return storage.Completion{Ok: true, Complete: slot != nil && slot.complete}
}
