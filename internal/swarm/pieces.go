package swarm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

// ErrRecycleClient asks the caller to restart the torrent client. Upload
// progress is saved, so the job resumes from its Drive checkpoint.
var ErrRecycleClient = errors.New("refresh torrent client at saved Drive checkpoint")

// ErrDiscoveryRestart asks for a restart after a magnet turned out private.
var ErrDiscoveryRestart = errors.New("restart with private torrent discovery disabled")

// MaxPeerDataPerClient bounds library memory growth per client. Tests lower it.
var MaxPeerDataPerClient int64 = 4 << 30

// maxHeap is for the whole process, so all parallel transfers share it.
const maxHeap = 384 << 20

// WindowBytes bounds the pieces of one transfer in RAM. The library downloads the
// whole window in the background, also while Drive receives an upload chunk.
// Tests lower it.
var WindowBytes int64 = MaxPiece

// PieceSource reads verified torrent bytes. It keeps a window of pieces in the
// RAM store that starts at the piece being read.
type PieceSource struct {
	t             *torrent.Torrent
	store         *Store
	current       int
	window        map[int]bool
	wanted        []bool
	writeErrors   chan error
	peerDataLimit int64
	windowBytes   int64
}

func NewPieceSource(t *torrent.Torrent, s *Store) *PieceSource {
	p := &PieceSource{t: t, store: s, current: -1, window: map[int]bool{}, writeErrors: make(chan error, 1), peerDataLimit: MaxPeerDataPerClient, windowBytes: WindowBytes}
	t.SetOnWriteChunkError(p.onWriteError)
	return p
}

func PieceRange(info *metainfo.Info, start, size int64) (first, end int) {
	return int(start / info.PieceLength), int((start + size + info.PieceLength - 1) / info.PieceLength)
}

func (p *PieceSource) Want(start, size int64) {
	if p.wanted == nil {
		p.wanted = make([]bool, p.t.NumPieces())
	}
	if size == 0 {
		return
	}
	first, end := PieceRange(p.t.Info(), start, size)
	for i := first; i < end; i++ {
		p.wanted[i] = true
	}
}

func (p *PieceSource) checkBudget() error {
	stats := p.t.Stats()
	if stats.BytesReadData.Int64() >= p.peerDataLimit {
		return ErrRecycleClient
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	if memory.HeapAlloc < maxHeap {
		return nil
	}
	// HeapAlloc includes garbage. Restart only when live memory is over the limit.
	runtime.GC()
	runtime.ReadMemStats(&memory)
	if memory.HeapAlloc >= maxHeap {
		return ErrRecycleClient
	}
	return nil
}

func (p *PieceSource) onWriteError(err error) {
	// Cancelled requests can still deliver late blocks. Storage rejects them;
	// the library re-pends them while their piece priority stays None.
	if errors.Is(err, errRetiredPiece) {
		return
	}
	select {
	case p.writeErrors <- err:
	default:
	}
}

// slide moves the window so that it starts at index. Buffers are ready before
// the library may request a piece.
func (p *PieceSource) slide(index int) error {
	info := p.t.Info()
	end := min(index+int(max(1, p.windowBytes/info.PieceLength)), p.t.NumPieces())
	for i := range p.window {
		if i >= index && i < end {
			continue
		}
		p.t.Piece(i).SetPriority(torrent.PiecePriorityNone)
		if !p.store.release(i, i >= end) {
			p.t.Piece(i).SetPriority(torrent.PiecePriorityReadahead)
			continue
		}
		p.t.Piece(i).UpdateCompletion()
		delete(p.window, i)
	}
	for i := index; i < end; i++ {
		if p.wanted != nil && !p.wanted[i] {
			continue
		}
		priority := torrent.PiecePriorityReadahead
		if i == index {
			priority = torrent.PiecePriorityNow
		}
		if !p.window[i] {
			if err := p.store.begin(i, int(info.Piece(i).Length())); err != nil {
				return err
			}
			p.window[i] = true
			p.t.Piece(i).UpdateCompletion()
		} else if i != index {
			continue
		}
		p.t.Piece(i).SetPriority(priority)
	}
	p.current = index
	return nil
}

func (p *PieceSource) selectPiece(ctx context.Context, index int) error {
	if err := p.checkBudget(); err != nil {
		return err
	}
	if p.current == index {
		return nil
	}
	if err := p.slide(index); err != nil {
		return err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(10 * time.Minute)
	defer deadline.Stop()
	for !p.t.Piece(index).State().Complete {
		if err := p.checkBudget(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("piece stalled for 10 minutes; job can resume")
		case err := <-p.writeErrors:
			return fmt.Errorf("torrent storage rejected a write: %w", err)
		case <-ticker.C:
		}
	}
	return nil
}

// ReadAt fills b with verified bytes from torrent offset off.
func (p *PieceSource) ReadAt(ctx context.Context, b []byte, off int64) error {
	info := p.t.Info()
	last := info.Piece(p.t.NumPieces() - 1)
	extent := last.Offset() + last.Length()
	if off < 0 || off > extent || int64(len(b)) > extent-off {
		return io.ErrUnexpectedEOF
	}
	for len(b) > 0 {
		index := int(off / info.PieceLength)
		if err := p.selectPiece(ctx, index); err != nil {
			return err
		}
		within := off - int64(index)*info.PieceLength
		n := min(int64(len(b)), info.Piece(index).Length()-within)
		if err := p.store.copyVerified(index, b[:n], within); err != nil {
			return err
		}
		b, off = b[n:], off+n
	}
	return nil
}
