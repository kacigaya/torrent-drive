package swarm

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/kacigaya/torrent-drive/internal/testkit"
	"golang.org/x/time/rate"
)

var benchmarkPeers = []struct {
	kib   int
	delay time.Duration
}{
	{100, 80 * time.Millisecond}, {200, 60 * time.Millisecond}, {300, 45 * time.Millisecond}, {400, 70 * time.Millisecond}, {500, 30 * time.Millisecond},
	{600, 50 * time.Millisecond}, {800, 40 * time.Millisecond}, {1000, 22 * time.Millisecond}, {1500, 35 * time.Millisecond}, {2000, 25 * time.Millisecond},
}

func slowLink(b *testing.B, target string, kib int, roundTrip time.Duration) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { listener.Close() })
	type packet struct {
		data []byte
		due  time.Time
	}
	pipe := func(dst, src net.Conn, limiter *rate.Limiter) {
		defer dst.Close()
		packets := make(chan packet, 1024)
		go func() {
			defer close(packets)
			for {
				data := make([]byte, 16<<10)
				n, err := src.Read(data)
				if n > 0 {
					limiter.WaitN(context.Background(), n)
					packets <- packet{data[:n], time.Now().Add(roundTrip / 2)}
				}
				if err != nil {
					return
				}
			}
		}()
		for p := range packets {
			time.Sleep(time.Until(p.due))
			dst.Write(p.data)
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			go pipe(client, server, rate.NewLimiter(rate.Limit(kib<<10), 16<<10))
			go pipe(server, client, rate.NewLimiter(rate.Inf, 0))
		}
	}()
	return listener.Addr().String()
}

func BenchmarkTransferFromSlowPeers(b *testing.B) {
	for _, size := range []struct{ piece, total int64 }{{2 << 20, 48 << 20}, {16 << 20, 96 << 20}, {64 << 20, 128 << 20}} {
		b.Run(fmt.Sprintf("piece=%dMiB", size.piece>>20), func(b *testing.B) {
			data := make([]byte, size.total)
			rand.NewChaCha8([32]byte{1}).Read(data)
			mi := testkit.Metainfo(data, size.piece)
			var peers []torrent.PeerInfo
			for _, p := range benchmarkPeers {
				seeder := testkit.StartSeeder(b, data, mi)
				peers = append(peers, torrent.PeerInfo{Addr: torrent.StringAddr(slowLink(b, seeder.ListenAddrs()[0].String(), p.kib, p.delay)), Trusted: true})
			}
			b.SetBytes(size.total)
			for b.Loop() {
				ram := NewStore()
				config := NewClientConfig(ram)
				config.DisableTrackers = true
				client, err := torrent.NewClient(config)
				if err != nil {
					b.Fatal(err)
				}
				spec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
				spec.DisallowDataDownload = true
				t, err := Add(b.Context(), client, spec)
				if err != nil {
					b.Fatal(err)
				}
				t.AddPeers(peers)
				source := NewPieceSource(t, ram)
				t.AllowDataDownload()
				buffer := make([]byte, 8<<20)
				var waiting, sending time.Duration
				for off := int64(0); off < size.total; off += int64(len(buffer)) {
					start := time.Now()
					if err = source.ReadAt(b.Context(), buffer, off); err != nil && err != io.EOF {
						b.Fatal(err)
					}
					waiting += time.Since(start)
					send := 200*time.Millisecond + time.Duration(len(buffer))*time.Second/(15<<20)
					time.Sleep(send)
					sending += send
				}
				client.Close()
				b.ReportMetric(100*float64(waiting)/float64(waiting+sending), "%waiting")
			}
		})
	}
}
