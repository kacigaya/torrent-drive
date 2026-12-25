package swarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"expvar"
	"fmt"
	mathrand "math/rand/v2"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/kacigaya/torrent-drive/internal/testkit"
	"golang.org/x/time/rate"
)

func TestRAMWindowAndVerificationGate(t *testing.T) {
	s := NewStore()
	if err := s.begin(0, 32768); err != nil {
		t.Fatal(err)
	}
	p := &piece{s, 0}
	next := &piece{s, 1}
	if _, err := next.WriteAt([]byte("x"), 0); err == nil {
		t.Fatal("inactive piece accepted data")
	}
	data := bytes.Repeat([]byte("z"), 32768)
	if _, err := p.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.copyVerified(0, make([]byte, 1), 0); err == nil {
		t.Fatal("unverified payload escaped")
	}
	if err := p.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(data))
	if err := s.copyVerified(0, out, 0); err != nil || !bytes.Equal(out, data) {
		t.Fatal("verified read failed", err)
	}
	if _, err := p.WriteAt([]byte("x"), 0); !errors.Is(err, errRetiredPiece) {
		t.Fatal("verified piece accepted new data", err)
	}
	s.release(0, false)
	if p.Completion().Complete {
		t.Fatal("released piece remained complete")
	}
	for i := 1; i < 100; i++ {
		if err := s.begin(i, 32768); err != nil {
			t.Fatal(err)
		}
		s.release(i, false)
	}
	if s.peak != 32768 {
		t.Fatalf("memory grew with torrent size: %d", s.peak)
	}
	if err := s.begin(100, MaxPiece+1); err == nil {
		t.Fatal("oversized piece accepted")
	}
}

func TestRealTorrentPeerToBoundedRAM(t *testing.T) {
	data := bytes.Repeat([]byte("Public domain test data.\n"), 40000)
	mi := testkit.Metainfo(data, 64<<10)
	seed := testkit.StartSeeder(t, data, mi)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.NoDHT = true
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	spec.DisallowDataDownload = true
	download, err := Add(context.Background(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Drop()
	download.AddClientPeer(seed)
	source := NewPieceSource(download, ram)
	source.windowBytes = 256 << 10
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for off := 0; off < len(data); {
		n := min(77777, len(data)-off)
		out := make([]byte, n)
		if err = source.ReadAt(ctx, out, int64(off)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out, data[off:off+n]) {
			t.Fatalf("torrent contents differ at %d", off)
		}
		off += n
	}
	if ram.peak > 256<<10 {
		t.Fatalf("RAM window grew to %d", ram.peak)
	}
}

func TestMetadataRejectsUnsafePathsAndLimits(t *testing.T) {
	mi := testkit.Metainfo([]byte("legal test"), 16384)
	info, _ := mi.UnmarshalInfo()
	for _, name := range []string{"../x", "..", "x/y", "x\\y", "\x00"} {
		v := info
		v.Name = name
		if validateInfo(&v) == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	info.PieceLength = MaxPiece + 1
	if validateInfo(&info) == nil {
		t.Fatal("accepted oversized pieces")
	}
	if _, err := ReadMetainfo(make([]byte, MaxMetadata+1)); err == nil {
		t.Fatal("accepted oversized metadata")
	}
}

func TestCorruptTorrentPieceIsRejected(t *testing.T) {
	expected := bytes.Repeat([]byte("verified original"), 200)
	mi := testkit.Metainfo(expected, 16<<10)
	seed := testkit.StartSeeder(t, bytes.Repeat([]byte("x"), len(expected)), mi)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.NoDHT = true
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	spec.DisallowDataDownload = true
	download, err := Add(context.Background(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Drop()
	download.AddClientPeer(seed)
	source := NewPieceSource(download, ram)
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if source.ReadAt(ctx, make([]byte, len(expected)), 0) == nil {
		t.Fatal("corrupt torrent data passed verification")
	}
	if (&piece{ram, 0}).Completion().Complete {
		t.Fatal("corrupt piece marked complete")
	}
}

func TestV2MultiFileOffsetsAndIntegrity(t *testing.T) {
	first, second := bytes.Repeat([]byte("a"), 3000), bytes.Repeat([]byte("b"), 3000)
	h1, h2 := sha256.Sum256(first), sha256.Sum256(second)
	info := metainfo.Info{Name: "v2-legal", MetaVersion: 2, PieceLength: 16 << 10, FileTree: metainfo.FileTree{Dir: map[string]metainfo.FileTree{
		"first.txt":  {File: metainfo.FileTreeFile{Length: 3000, PiecesRoot: string(h1[:])}},
		"second.txt": {File: metainfo.FileTreeFile{Length: 3000, PiecesRoot: string(h2[:])}},
	}}}
	encoded, err := bencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: encoded}
	data := make([]byte, (16<<10)+3000)
	copy(data, first)
	copy(data[16<<10:], second)
	seed := testkit.StartSeeder(t, data, mi)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.NoDHT = true
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		t.Fatal(err)
	}
	spec.DisallowDataDownload = true
	download, err := Add(context.Background(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Drop()
	download.AddClientPeer(seed)
	source := NewPieceSource(download, ram)
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i, file := range download.Files() {
		out := make([]byte, file.Length())
		if err = source.ReadAt(ctx, out, file.Offset()); err != nil {
			t.Fatal(err)
		}
		wanted := first
		if i == 1 {
			wanted = second
		}
		if !bytes.Equal(out, wanted) {
			t.Fatal("v2 file differs")
		}
	}
}

func Test200GiBMetadataFitsWithoutPayloadAllocation(t *testing.T) {
	info := metainfo.Info{Name: "large.bin", Length: 200 << 30, PieceLength: 16 << 20, Pieces: make([]byte, (200<<30)/(16<<20)*20)}
	if err := validateInfo(&info); err != nil {
		t.Fatal(err)
	}
	s := NewStore()
	if _, err := s.OpenTorrent(context.Background(), &info, metainfo.Hash{}); err != nil {
		t.Fatal(err)
	}
	if len(s.slots)+len(s.free) != 0 {
		t.Fatal("opening a large torrent allocated payload storage")
	}
	if err := s.begin(0, int(info.PieceLength)); err != nil {
		t.Fatal(err)
	}
	if s.peak != 16<<20 {
		t.Fatal("large torrent exceeded one piece buffer")
	}
}

func TestMismatchedV1MetadataIsRejected(t *testing.T) {
	mi := testkit.Metainfo([]byte("legal metadata integrity test"), 16<<10)
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		t.Fatal(err)
	}
	spec.InfoHash[0] ^= 0xff
	ram := NewStore()
	config := NewClientConfig(ram)
	config.NoDHT = true
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err = Add(ctx, c, spec); err == nil {
		t.Fatal("metadata did not match requested v1 infohash but was accepted")
	}
}

func TestLateRetiredBlocksAreDroppedWithoutFailingActivePiece(t *testing.T) {
	s := NewStore()
	s.begin(0, 16384)
	old := &piece{s, 0}
	s.release(0, false)
	s.begin(1, 16384)
	p := &PieceSource{store: s, writeErrors: make(chan error, 1)}
	if _, err := old.WriteAt([]byte("late block"), 0); !errors.Is(err, errRetiredPiece) {
		t.Fatal("expected a retired-piece write", err)
	} else {
		p.onWriteError(err)
	}
	if len(p.writeErrors) != 0 {
		t.Fatal("late cancelled block failed the active piece")
	}
	if !bytes.Equal(s.slots[1].data, make([]byte, 16384)) {
		t.Fatal("late block changed the active piece")
	}
	future := &piece{s, 2}
	_, err := future.WriteAt([]byte("unexpected block"), 0)
	if !errors.Is(err, errInactivePiece) {
		t.Fatal("unrequested future piece accepted")
	}
	p.onWriteError(err)
	if len(p.writeErrors) != 1 {
		t.Fatal("unexpected future write did not fail safely")
	}
}

func TestPartialPieceStaysWhenWindowMovesBack(t *testing.T) {
	s := NewStore()
	for i := range 3 {
		if err := s.begin(i, 16384); err != nil {
			t.Fatal(err)
		}
	}
	(&piece{s, 1}).WriteAt([]byte("verified"), 0)
	(&piece{s, 1}).MarkComplete()
	(&piece{s, 2}).WriteAt([]byte("partial"), 0)
	if !s.release(0, true) || !s.release(1, true) {
		t.Fatal("kept a piece without unverified blocks")
	}
	if s.release(2, true) {
		t.Fatal("dropped blocks that the library still counts")
	}
	if _, err := (&piece{s, 2}).WriteAt([]byte("rest"), 7); err != nil {
		t.Fatal("kept piece rejected its next block", err)
	}
	if !s.release(2, false) || len(s.slots) != 0 {
		t.Fatal("piece behind the reader stayed in RAM")
	}
}

func TestWindowRewindsWithSinglePeerWithoutFailedHashes(t *testing.T) {
	data := make([]byte, 24<<20)
	mathrand.NewChaCha8([32]byte{2}).Read(data)
	mi := testkit.Metainfo(data, 1<<20)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.DisableTrackers = true
	config.DownloadRateLimiter = rate.NewLimiter(24<<20, 64<<10)
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	spec.DisallowDataDownload = true
	download, err := Add(t.Context(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	download.AddClientPeer(testkit.StartSeeder(t, data, mi))
	source := NewPieceSource(download, ram)
	source.windowBytes = 6 << 20
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	failed := expvar.Get("pieceHashedNotCorrect").(*expvar.Int)
	before := failed.Value()
	buffer := make([]byte, 2<<20)
	for _, off := range []int{0, 2, 1, 3, 5, 4, 3, 6, 8, 7, 9, 11, 10, 12, 20, 19, 21, 22, 21} {
		if err = source.ReadAt(ctx, buffer, int64(off)<<20); err != nil {
			t.Fatal(off, err)
		}
		if !bytes.Equal(buffer, data[off<<20:off<<20+len(buffer)]) {
			t.Fatal("rewind corrupted payload", off)
		}
	}
	if got := failed.Value() - before; got != 0 {
		t.Fatalf("%d pieces failed their hash after a rewind", got)
	}
}

func TestMultiplePeersAcrossEvictedPieces(t *testing.T) {
	data := bytes.Repeat([]byte("Legal public-domain swarm data.\n"), 500000)
	mi := testkit.Metainfo(data, 1<<20)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.NoDHT = true
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	spec.DisallowDataDownload = true
	download, err := Add(context.Background(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Drop()
	for i := 0; i < 8; i++ {
		download.AddClientPeer(testkit.StartSeeder(t, data, mi))
	}
	source := NewPieceSource(download, ram)
	source.windowBytes = 4 << 20
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	buffer := make([]byte, 3<<20)
	for off := 0; off < len(data); {
		n := min(len(buffer), len(data)-off)
		if err = source.ReadAt(ctx, buffer[:n], int64(off)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buffer[:n], data[off:off+n]) {
			t.Fatal("swarm corrupted payload")
		}
		off += n
	}
	if ram.peak != 4<<20 {
		t.Fatal("swarm did not use exactly its window", ram.peak)
	}
	for _, off := range []int{4 << 20, 0, 8 << 20} {
		if err = source.ReadAt(ctx, buffer, int64(off)); err != nil {
			t.Fatal("rewind failed", err)
		}
		if !bytes.Equal(buffer, data[off:off+len(buffer)]) {
			t.Fatal("rewind corrupted payload")
		}
	}
	source.peerDataLimit = 1
	if err = source.ReadAt(ctx, buffer, 0); !errors.Is(err, ErrRecycleClient) {
		t.Fatal("peer-data budget did not trigger a controlled refresh", err)
	}
}

func TestPeerUploadsAcrossEvictedPieces(t *testing.T) {
	if os.Getenv("TORRENT_DRIVE_UPLOAD_RISK") == "" {
		t.Skip("known risk: peers that request an evicted piece are dropped; set TORRENT_DRIVE_UPLOAD_RISK=1 to measure")
	}
	for _, seed := range []bool{false, true} {
		t.Run(fmt.Sprintf("seed=%v", seed), func(t *testing.T) {
			data := bytes.Repeat([]byte("Legal public-domain upload data.\n"), 250000)
			mi := testkit.Metainfo(data, 256<<10)
			ram := NewStore()
			config := NewClientConfig(ram)
			config.NoDHT = true
			config.DisableTrackers = true
			config.NoUpload = false
			config.Seed = seed
			config.UploadRateLimiter = rate.NewLimiter(16<<20, 64<<10)
			var closed atomic.Int64
			config.Callbacks.PeerConnClosed = func(*torrent.PeerConn) { closed.Add(1) }
			c, err := torrent.NewClient(config)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
			spec.DisallowDataDownload = true
			spec.DisallowDataUpload = true
			download, err := Add(context.Background(), c, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer download.Drop()
			seeder := testkit.StartSeeder(t, data, mi)
			isolatedClient, isolated := testkit.StartLeecher(t, mi)
			reciprocalClient, reciprocal := testkit.StartLeecher(t, mi)
			reciprocal.AddClientPeer(seeder)
			download.AddClientPeer(seeder)
			download.AddClientPeer(isolatedClient)
			download.AddClientPeer(reciprocalClient)
			missing := expvar.Get("requestsReceivedForMissingPieces").(*expvar.Int)
			missingBefore := missing.Value()
			source := NewPieceSource(download, ram)
			download.AllowDataUpload()
			download.AllowDataDownload()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			buffer := make([]byte, 100<<10)
			for off := 0; off < len(data); {
				n := min(len(buffer), len(data)-off)
				if err = source.ReadAt(ctx, buffer[:n], int64(off)); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(buffer[:n], data[off:off+n]) {
					t.Fatal("upload changed downloaded payload")
				}
				off += n
				time.Sleep(10 * time.Millisecond)
			}
			if ram.peak > int(source.windowBytes) {
				t.Fatalf("RAM window grew to %d", ram.peak)
			}
			ours, isolatedStats, reciprocalStats := download.Stats(), isolated.Stats(), reciprocal.Stats()
			t.Logf("uploaded=%d isolatedRead=%d reciprocalRead=%d missingPieceRequests=%d closedConns=%d",
				ours.BytesWrittenData.Int64(), isolatedStats.BytesReadData.Int64(), reciprocalStats.BytesReadData.Int64(),
				missing.Value()-missingBefore, closed.Load())
			if got := missing.Value() - missingBefore; got != 0 {
				t.Errorf("peers requested %d evicted pieces; each request closes a connection", got)
			}
		})
	}
}

func TestWindowSkipsUnwantedPieces(t *testing.T) {
	const size = 64 << 10
	data := bytes.Repeat([]byte("Public domain test data.\n"), 40000)[:12*size]
	mi := testkit.Metainfo(data, size)
	seed := testkit.StartSeeder(t, data, mi)
	ram := NewStore()
	config := NewClientConfig(ram)
	config.DisableTrackers = true
	c, err := torrent.NewClient(config)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	spec.DisallowDataDownload = true
	download, err := Add(t.Context(), c, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer download.Drop()
	download.AddClientPeer(seed)
	source := NewPieceSource(download, ram)
	source.Want(size+10, size)
	source.Want(5*size, 0)
	source.Want(8*size, 2*size)
	download.AllowDataDownload()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, read := range [][2]int64{{size + 10, size}, {8 * size, 2 * size}} {
		out := make([]byte, read[1])
		if err = source.ReadAt(ctx, out, read[0]); err != nil || !bytes.Equal(out, data[read[0]:read[0]+read[1]]) {
			t.Fatal("wanted bytes differ", err)
		}
	}
	stats := download.Stats()
	if got := stats.BytesReadData.Int64(); got != 4*size {
		t.Fatalf("downloaded %d bytes, want %d", got, 4*size)
	}
}
