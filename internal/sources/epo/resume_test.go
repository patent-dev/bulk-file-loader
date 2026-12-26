package epo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/config"
	"github.com/patent-dev/bulk-file-loader/internal/database"
	"github.com/patent-dev/bulk-file-loader/internal/database/dbtest"
	"github.com/patent-dev/bulk-file-loader/internal/downloader"
	"github.com/patent-dev/bulk-file-loader/internal/hooks"
	"github.com/patent-dev/bulk-file-loader/internal/sources"
	bdds "github.com/patent-dev/epo-bdds"
)

// bddsServer serves one file the way BDDS was seen to on 2026-12-26: under
// a strong ETag, with ranges, and with the whole file when If-Range names
// another ETag. net/http's ServeContent answers the same way.
type bddsServer struct {
	*httptest.Server
	content []byte
	etag    string
	// holdAt, when above 0, is the byte of the file before which every
	// response stops and stays open, as a stream does that is still running
	// when the process is stopped.
	holdAt atomic.Int64

	mu       sync.Mutex
	requests []rangeRequest
}

// rangeRequest is what a download request asked for.
type rangeRequest struct{ Range, IfRange string }

// heldWriter passes a response on up to the server's holdAt.
type heldWriter struct {
	http.ResponseWriter
	srv *bddsServer
	req *http.Request
	at  int64 // offset in the file of the next byte
}

func (w *heldWriter) WriteHeader(code int) {
	if code == http.StatusPartialContent {
		_, _ = fmt.Sscanf(w.Header().Get("Content-Range"), "bytes %d-", &w.at)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *heldWriter) Write(b []byte) (int, error) {
	hold := w.srv.holdAt.Load()
	if hold == 0 || w.at+int64(len(b)) <= hold {
		n, err := w.ResponseWriter.Write(b)
		w.at += int64(n)
		return n, err
	}
	n, _ := w.ResponseWriter.Write(b[:max(hold-w.at, 0)])
	w.at += int64(n)
	w.ResponseWriter.(http.Flusher).Flush()
	<-w.req.Context().Done()
	return n, w.req.Context().Err()
}

func newBDDSServer(t *testing.T, content []byte) *bddsServer {
	t.Helper()
	s := &bddsServer{content: content, etag: bddsETag}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bdds/bdds-bff-service/prod/api/products/20/delivery/470/file/7850/download" {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		s.requests = append(s.requests, rangeRequest{r.Header.Get("Range"), r.Header.Get("If-Range")})
		content, etag := s.content, s.etag
		s.mu.Unlock()
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/zip")
		http.ServeContent(&heldWriter{ResponseWriter: w, srv: s, req: r}, r, "", time.Time{}, bytes.NewReader(content))
	}))
	t.Cleanup(s.Close)
	return s
}

// seen returns the requests since the last call.
func (s *bddsServer) seen() []rangeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.requests
	s.requests = nil
	return out
}

func (s *bddsServer) replace(content []byte, etag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.content, s.etag = content, etag
}

// loader is the database and download directory of one installation.
type loader struct {
	db  *database.DB
	cfg *config.Config
	srv *bddsServer
}

func newLoader(t *testing.T, srv *bddsServer) *loader {
	t.Helper()
	db, err := database.New(dbtest.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.Create(&database.Source{ID: SourceID, Name: SourceName, Enabled: true})
	db.Create(&database.Product{ID: "20", SourceID: SourceID, Name: "Full text ES"})
	db.Create(&database.Delivery{ID: "470", ProductID: "20", Name: "2025/09"})
	file := database.File{ID: "7850", DeliveryID: "470", ProductID: "20", SourceID: SourceID, ExternalID: "7850",
		FileName: "Full_Text_ES_frontfile.zip", FileSize: int64(len(srv.content)), DownloadURI: "20/470/7850"}
	if err := db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	return &loader{db: db, srv: srv, cfg: &config.Config{DataDir: t.TempDir(), MaxConcurrent: 2, MaxAttempts: 3, DownloadTimeout: 60, StallTimeout: 5}}
}

// process returns the downloader of a newly started process: the adapter as
// registered in production, with the library's client pointed at the local
// server (which asks for no credentials).
func (l *loader) process(t *testing.T) *downloader.Downloader {
	t.Helper()
	registry := sources.NewRegistry(l.db, l.cfg)
	a := New()
	registry.Register(a)
	client, err := bdds.NewClient(&bdds.Config{BaseURL: l.srv.URL, Timeout: 5 * time.Second, RetryDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	a.client = client
	return downloader.New(l.db, registry, hooks.New(l.db), l.cfg)
}

// partial returns the path of the one partial file in the download
// directory, "" when there is none.
func (l *loader) partial(t *testing.T) string {
	t.Helper()
	var found string
	_ = filepath.WalkDir(l.cfg.DataDir, func(path string, _ fs.DirEntry, _ error) error {
		if strings.HasSuffix(path, ".tmp") {
			found = path
		}
		return nil
	})
	return found
}

// record reads the resume record next to the partial file.
func (l *loader) record(t *testing.T) sources.ResumePoint {
	t.Helper()
	var at sources.ResumePoint
	raw, err := os.ReadFile(l.partial(t) + ".resume")
	if err != nil {
		t.Fatalf("no resume record: %v", err)
	}
	if err := json.Unmarshal(raw, &at); err != nil {
		t.Fatalf("resume record %s: %v", raw, err)
	}
	return at
}

// runUntilHeld starts the workers of a process on the file and returns once
// the first size bytes of it are in the partial file and the stream stands
// still. stop ends the workers with the given cause, nil for none.
func (l *loader) runUntilHeld(t *testing.T, size int64) (stop func(cause error)) {
	t.Helper()
	l.srv.holdAt.Store(size)
	d := l.process(t)
	if _, err := d.Enqueue([]string{"7850"}, "cli"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	stopped := make(chan struct{})
	go func() { d.RunWorkers(ctx, "host:1", []string{"7850"}); close(stopped) }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if info, err := os.Stat(l.partial(t)); err == nil && info.Size() == size {
			break
		}
		if time.Now().After(deadline) {
			cancel(nil)
			t.Fatalf("the partial file did not reach %d bytes", size)
		}
	}
	return func(cause error) {
		cancel(cause)
		<-stopped
		l.srv.holdAt.Store(0)
	}
}

// finish runs a new process over the queue and returns the stored file and
// its download entry.
func (l *loader) finish(t *testing.T) ([]byte, database.DownloadEntry) {
	t.Helper()
	d := l.process(t)
	if _, err := d.Enqueue([]string{"7850"}, "cli"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.RunWorkers(ctx, "host:2", []string{"7850"})
	var entry database.DownloadEntry
	if err := l.db.Where("file_id = ? AND status = ?", "7850", database.DownloadStatusCompleted).First(&entry).Error; err != nil {
		t.Fatalf("no completed download: %v", err)
	}
	stored, err := os.ReadFile(entry.LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if left := l.partial(t); left != "" {
		t.Errorf("partial file %s left after the download", left)
	}
	return stored, entry
}

func sha256Of(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// bddsContent is a file of the captured size.
func bddsContent(size int) []byte {
	return bytes.Repeat([]byte("Full_Text_ES_frontfile "), size/23+1)[:size]
}

func TestStoppedDownloadIsContinued(t *testing.T) {
	const held = 150000
	cases := []struct {
		name  string
		cause error
	}{
		// "file download" without a server, stopped by SIGTERM or Ctrl-C:
		// the command's context ends without a cause.
		{"download command stopped by a signal", nil},
		// "serve" stopped by SIGTERM: the core cancels with ErrShutdown.
		{"server shut down", downloader.ErrShutdown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			content := bddsContent(bddsFileSize)
			srv := newBDDSServer(t, content)
			l := newLoader(t, srv)
			stop := l.runUntilHeld(t, held)
			stop(c.cause)

			// The partial file and its record are there, the job waits.
			partial := l.partial(t)
			if info, err := os.Stat(partial); err != nil || info.Size() != held {
				t.Fatalf("partial file after the stop: %v, %v; want %d bytes", info, err, held)
			}
			if at, want := l.record(t), (sources.ResumePoint{Offset: held, Validator: bddsETag}); at != want {
				t.Fatalf("record after the stop = %+v, want %+v", at, want)
			}
			var job database.DownloadJob
			if err := l.db.First(&job, "file_id = ?", "7850").Error; err != nil || job.State != database.JobQueued || job.Attempts != 0 {
				t.Errorf("job = %+v (%v), want it queued with no attempt counted", job, err)
			}
			srv.seen()

			// The next process asks for the rest of that very file.
			stored, entry := l.finish(t)
			if !bytes.Equal(stored, content) || entry.LocalChecksum != sha256Of(content) {
				t.Errorf("stored %d bytes (%s), want the file (%s)", len(stored), entry.LocalChecksum, sha256Of(content))
			}
			if entry.ResumedFrom != held || entry.StreamResumes != 0 {
				t.Errorf("entry = continued from %d, %d stream resumes; want %d and 0", entry.ResumedFrom, entry.StreamResumes, held)
			}
			want := []rangeRequest{{Range: fmt.Sprintf("bytes=%d-", held), IfRange: bddsETag}}
			if got := srv.seen(); len(got) != 1 || got[0] != want[0] {
				t.Errorf("requests of the second run = %+v, want %+v", got, want)
			}
		})
	}
}

func TestKilledDownloadIsContinued(t *testing.T) {
	// Large enough for the record to follow the transfer twice (it does
	// every 16 MiB): 40 MiB, of which 36 are stored when the process dies.
	const size, held = 40 << 20, 36 << 20
	content := bddsContent(size)
	srv := newBDDSServer(t, content)
	l := newLoader(t, srv)
	stop := l.runUntilHeld(t, held)

	// SIGKILL: what is on disk now is all that is left, and the job stays
	// claimed by the dead process until its lease runs out.
	partial := l.partial(t)
	at := l.record(t)
	record, err := os.ReadFile(partial + ".resume")
	if err != nil {
		t.Fatal(err)
	}
	if at.Validator != bddsETag || at.Offset < held-(16<<20) || at.Offset > held {
		t.Fatalf("record at the kill = %+v, want at most 16 MiB behind the 36 MiB stored, under the ETag", at)
	}
	var claimed database.DownloadJob
	if err := l.db.First(&claimed, "file_id = ?", "7850").Error; err != nil {
		t.Fatal(err)
	}
	stop(nil)
	// Undo what the stopped process did on its way out.
	if err := os.WriteFile(partial+".resume", record, 0o644); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Add(-time.Minute)
	l.db.Model(&database.DownloadJob{}).Where("file_id = ?", "7850").Updates(map[string]any{
		"state": database.JobRunning, "claimed_by": claimed.ClaimedBy, "attempts": claimed.Attempts, "lease_until": expired})
	srv.seen()

	stored, entry := l.finish(t)
	if !bytes.Equal(stored, content) || entry.LocalChecksum != sha256Of(content) {
		t.Errorf("stored %d bytes (%s), want the file (%s)", len(stored), entry.LocalChecksum, sha256Of(content))
	}
	if entry.ResumedFrom != at.Offset {
		t.Errorf("continued from %d, want the recorded %d", entry.ResumedFrom, at.Offset)
	}
	want := rangeRequest{Range: fmt.Sprintf("bytes=%d-", at.Offset), IfRange: bddsETag}
	if got := srv.seen(); len(got) != 1 || got[0] != want {
		t.Errorf("requests of the next run = %+v, want one: %+v", got, want)
	}
}

func TestFreshDownloadIsOneRequest(t *testing.T) {
	content := bddsContent(bddsFileSize)
	srv := newBDDSServer(t, content)
	l := newLoader(t, srv)
	stored, entry := l.finish(t)
	if !bytes.Equal(stored, content) || entry.LocalChecksum != sha256Of(content) || entry.ResumedFrom != 0 || entry.StreamResumes != 0 {
		t.Errorf("stored %d bytes (%s), continued from %d, %d stream resumes; want the file in one attempt without a stream cut",
			len(stored), entry.LocalChecksum, entry.ResumedFrom, entry.StreamResumes)
	}
	if got := srv.seen(); len(got) != 1 || got[0] != (rangeRequest{}) {
		t.Errorf("requests = %+v, want one for the whole file", got)
	}
}

func TestStoppedDownloadOfReplacedFileStartsFromZero(t *testing.T) {
	const held = 150000
	srv := newBDDSServer(t, bddsContent(bddsFileSize))
	l := newLoader(t, srv)
	stop := l.runUntilHeld(t, held)
	stop(nil)
	// BDDS replaces the file before the next run.
	replaced := bytes.Repeat([]byte("replaced "), 20000)
	srv.replace(replaced, bddsStaleETag)
	srv.seen()

	stored, entry := l.finish(t)
	if !bytes.Equal(stored, replaced) || entry.LocalChecksum != sha256Of(replaced) || entry.ResumedFrom != 0 {
		t.Errorf("stored %d bytes (%s) continued from %d, want the replaced file from zero", len(stored), entry.LocalChecksum, entry.ResumedFrom)
	}
	if got := srv.seen(); len(got) == 0 || got[0] != (rangeRequest{Range: fmt.Sprintf("bytes=%d-", held), IfRange: bddsETag}) {
		t.Errorf("requests = %+v, want the first to ask for the rest of the old file under its ETag", got)
	}
}
