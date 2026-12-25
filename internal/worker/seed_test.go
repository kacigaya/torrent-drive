package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kacigaya/torrent-drive/internal/drive"
	"github.com/kacigaya/torrent-drive/internal/jobs"
	"github.com/kacigaya/torrent-drive/internal/testkit"
	"golang.org/x/time/rate"
)

func TestSeedReadFillsPaddingGapsWithZeros(t *testing.T) {
	fake := testkit.NewFakeDrive(t)
	fake.Data, fake.Complete = []byte("abcdefgh"), true
	s := newSeeds(drive.NewForTest(fake.Server.URL, fake.Server.Client()))
	files := []drive.Transfer{{ID: "a", Start: 0, Size: 3}, {ID: "b", Start: 5, Size: 4}}
	out := make([]byte, 8)
	if err := s.read(files, out, 1); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, []byte("bc\x00\x00abcd")) {
		t.Fatalf("read %q", out)
	}
}

func TestSeedCacheSharesAndLimitsDriveReads(t *testing.T) {
	fake := testkit.NewFakeDrive(t)
	fake.Data, fake.Complete = bytes.Repeat([]byte("x"), 2*seedBlock), true
	s := newSeeds(drive.NewForTest(fake.Server.URL, fake.Server.Client()))
	s.cache.reads.SetLimit(0)
	s.cache.reads.SetBurst(1)
	files := []drive.Transfer{{ID: "a", Size: int64(len(fake.Data))}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := s.read(files, make([]byte, 1), 0); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := s.read(files, make([]byte, 1), seedBlock); err == nil || fake.Reads != 1 {
		t.Fatalf("err=%v Drive reads=%d", err, fake.Reads)
	}
}

func TestFinishedJobSeedsFromDrive(t *testing.T) {
	data := bytes.Repeat([]byte("Legal public-domain seed data.\n"), 100000)
	mi := testkit.Metainfo(data, 256<<10)
	var metadata bytes.Buffer
	mi.Write(&metadata)
	fake := testkit.NewFakeDrive(t)
	fake.Data, fake.Complete = data, true
	sum := sha256.Sum256(data)
	s := New(t.TempDir(), drive.NewForTest(fake.Server.URL, fake.Server.Client()))
	j := &jobs.Job{ID: jobs.NewID(), Folder: "parent-id", Status: jobs.Complete, Files: []drive.Transfer{{Path: "legal-test.txt", ID: "file-id", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Verified: true}}}
	if err := s.store.SaveTorrent(j.ID, metadata.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Save(j); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.startSeeding(ctx, j.ID); err == nil {
		t.Fatal("seeding started while worker uploads are off")
	}
	s.settings.UploadRate = 1024
	s.uploads.SetLimit(rate.Inf)
	defer s.seeds.close()
	if err := os.Chmod(s.store.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := s.startSeeding(ctx, j.ID)
	if seeding, _ := s.seeds.status(j.ID); err == nil || err.Error() != "cannot save job metadata" || seeding {
		t.Fatalf("unsaved seeding: err=%v seeding=%v", err, seeding)
	}
	if err := os.Chmod(s.store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.startSeeding(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	leecherClient, leecher := testkit.StartLeecher(t, mi)
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for done := false; !done; {
		s.seeds.torrents[j.ID].AddClientPeer(leecherClient)
		select {
		case <-leecher.Complete().On():
			done = true
		case <-retry.C:
		case <-ctx.Done():
			t.Fatal("leecher did not finish from the Drive-backed seed")
		}
	}
	reader := leecher.NewReader()
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("leecher received different data", err)
	}
	if seeding, sent := s.seeds.status(j.ID); !seeding || sent < int64(len(data)) {
		t.Fatalf("seeding=%v sent=%d", seeding, sent)
	}
	if blocks := (len(data) + seedBlock - 1) / seedBlock; fake.Reads > 2*blocks {
		t.Fatalf("%d Drive reads for %d blocks", fake.Reads, blocks)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/jobs/"+j.ID+"/unseed", nil))
	saved, _ := s.store.Find(j.ID)
	if seeding, _ := s.seeds.status(j.ID); w.Code != 204 || seeding || saved.Seeding {
		t.Fatal("unseed did not stop seeding", w.Code)
	}
}
