package downloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/internal/database"
	"github.com/patent-dev/bulk-file-loader/internal/sources"
)

// The ETags are those EPO BDDS sent on 2026-12-26 for product 20, delivery
// 470, file 7850 (storage path plus generation number), and the stale value
// it answered with the whole file.
const (
	bddsETag      = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1756994543836756"`
	bddsOtherETag = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1111111111111111"`
)

// stream scripts one call of rangeAdapter.
type scriptedStream struct {
	// cut breaks the stream after that many bytes.
	cut int
	// fail breaks it before the source answered: nothing is written.
	fail bool
	// rejectAfter makes the source refuse to continue after that many bytes
	// were written, as when a file is replaced while it is downloaded.
	rejectAfter int
	// resumes is how often the call continued a cut stream before the
	// source refused.
	resumes int
	// wrongNext makes the adapter report a resume point that is not where
	// the stream stopped.
	wrongNext bool
	// hold keeps the stream open after its bytes until the download is
	// stopped.
	hold bool
	// noETag makes the source send no ETag with this stream.
	noETag bool
}

// rangeAdapter stands in for a source that serves ranges under an ETag, as
// BDDS does: it continues from an offset only when the ETag still names its
// content, and an offset at the end of the file is a complete file. Calls
// beyond the script deliver the rest of the file.
type rangeAdapter struct {
	mockAdapter
	mu      sync.Mutex
	content []byte
	etag    string
	script  []scriptedStream
	resumes int
	calls   []sources.ResumePoint
	// deadlines holds the deadline of each call's context.
	deadlines []time.Time
	// afterCut, when set, runs after each cut stream.
	afterCut func()
	// held is closed when a stream is being held open.
	held chan struct{}
	// chunk, when set, is the size of the writes a stream is made in.
	chunk int
	// onCall, when set, runs when the n-th call starts; onWrite after each
	// write, with the bytes of the file stored by then.
	onCall  func(n int)
	onWrite func(at int64)
	// looseCheckpoints makes it report points that cannot be continued:
	// one without an ETag and one that is not where the file ends.
	looseCheckpoints bool
}

func (a *rangeAdapter) DownloadFileFrom(ctx context.Context, _ sources.FileInfo, from sources.ResumePoint, w io.Writer, progress sources.ProgressFunc, checkpoint sources.CheckpointFunc) (sources.ResumeResult, error) {
	a.mu.Lock()
	n := len(a.calls)
	a.calls = append(a.calls, from)
	deadline, _ := ctx.Deadline()
	a.deadlines = append(a.deadlines, deadline)
	content, etag := a.content, a.etag
	a.mu.Unlock()

	var step scriptedStream
	scripted := n < len(a.script)
	if scripted {
		step = a.script[n]
	}
	if a.onCall != nil {
		a.onCall(n)
	}
	if step.fail {
		return sources.ResumeResult{Next: from}, errors.New("dial tcp: connection refused")
	}
	if from.Offset > 0 && (from.Validator != etag || from.Offset > int64(len(content))) {
		return sources.ResumeResult{}, fmt.Errorf("%w: the file changed on the server", sources.ErrResumeRejected)
	}
	rest := content[from.Offset:]
	write := func(b []byte) (int64, error) {
		at := from.Offset
		for len(b) > 0 {
			piece := b
			if a.chunk > 0 {
				piece = b[:min(a.chunk, len(b))]
			}
			if _, err := w.Write(piece); err != nil {
				return 0, err
			}
			b = b[len(piece):]
			at += int64(len(piece))
			progress(at, int64(len(content)))
			// The ETag came with the response headers.
			switch {
			case checkpoint == nil || step.noETag:
			case a.looseCheckpoints:
				checkpoint(sources.ResumePoint{Offset: at})
				checkpoint(sources.ResumePoint{Offset: at + 500, Validator: etag})
			default:
				checkpoint(sources.ResumePoint{Offset: at, Validator: etag})
			}
			if a.onWrite != nil {
				a.onWrite(at)
			}
		}
		return at, nil
	}
	switch {
	case step.rejectAfter > 0:
		if _, err := write(rest[:step.rejectAfter]); err != nil {
			return sources.ResumeResult{}, err
		}
		if a.afterCut != nil {
			a.afterCut()
		}
		return sources.ResumeResult{Resumes: step.resumes}, fmt.Errorf("%w: the file changed on the server", sources.ErrResumeRejected)
	case scripted:
		at, err := write(rest[:step.cut])
		if err != nil {
			return sources.ResumeResult{}, err
		}
		cause := errStreamReset
		if step.hold {
			close(a.held)
			<-ctx.Done()
			cause = ctx.Err()
		}
		if a.afterCut != nil {
			a.afterCut()
		}
		if step.wrongNext {
			at += 5000
		}
		if step.noETag {
			etag = ""
		}
		return sources.ResumeResult{Next: sources.ResumePoint{Offset: at, Validator: etag}}, cause
	}
	if _, err := write(rest); err != nil {
		return sources.ResumeResult{}, err
	}
	return sources.ResumeResult{Resumes: a.resumes}, nil
}

func (a *rangeAdapter) replace(content []byte, etag string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.content, a.etag = content, etag
}

func (a *rangeAdapter) requests() []sources.ResumePoint {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

// fileContent is 36864 bytes of the seed.
func fileContent(seed string) []byte {
	return bytes.Repeat([]byte(seed), 4096)
}

func checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// rangeQueue sets up a downloader with one file of a rangeAdapter queued.
func rangeQueue(t *testing.T, a *rangeAdapter) (*database.DB, *Downloader, string) {
	t.Helper()
	db, registry, hooksManager, cfg := setupTestEnv(t)
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	return db, d, ids[0]
}

// downloadedFile returns the stored file and its completed download entry,
// and checks that nothing is left next to it.
func downloadedFile(t *testing.T, db *database.DB, id string) ([]byte, database.DownloadEntry) {
	t.Helper()
	var entry database.DownloadEntry
	if err := db.Where("file_id = ? AND status = ?", id, database.DownloadStatusCompleted).First(&entry).Error; err != nil {
		t.Fatalf("no completed download entry: %v", err)
	}
	stored, err := os.ReadFile(entry.LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(entry.LocalPath + ".*"); len(left) != 0 {
		t.Errorf("files left next to the download: %v", left)
	}
	return stored, entry
}

func partialPath(t *testing.T, db *database.DB, d *Downloader, id string) string {
	t.Helper()
	var file database.File
	if err := db.First(&file, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return d.getDownloadPath(&file) + partialSuffix
}

// leftPartial describes what is on disk for a file that is not downloaded:
// the size of the partial file (-1 when there is none) and its record.
func leftPartial(t *testing.T, partial string) (int64, sources.ResumePoint) {
	t.Helper()
	size := int64(-1)
	if info, err := os.Stat(partial); err == nil {
		size = info.Size()
	}
	var at sources.ResumePoint
	if raw, err := os.ReadFile(partial + resumeSuffix); err == nil {
		if err := json.Unmarshal(raw, &at); err != nil {
			t.Fatalf("resume record: %v", err)
		}
	}
	if left, _ := filepath.Glob(partial + resumeSuffix + ".*"); len(left) != 0 {
		t.Errorf("unfinished resume record left: %v", left)
	}
	return size, at
}

// leavePartial writes a partial file and its record as an earlier attempt
// would have left them.
func leavePartial(t *testing.T, partial string, content []byte, at sources.ResumePoint) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(partial), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partial, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if at != (sources.ResumePoint{}) {
		raw, _ := json.Marshal(at)
		if err := os.WriteFile(partial+resumeSuffix, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// waitFor polls until cond holds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startWorkers runs queue workers until the test ends.
func startWorkers(t *testing.T, d *Downloader, owner string) context.CancelCauseFunc {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	stopped := make(chan struct{})
	go func() { d.RunWorkers(ctx, owner, nil); close(stopped) }()
	stop := func(cause error) { cancel(cause); <-stopped }
	t.Cleanup(func() { stop(ErrShutdown) })
	return stop
}

func TestQueueContinuesPartialFile(t *testing.T) {
	fastQueue(t)
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag, script: []scriptedStream{{cut: 15000}, {cut: 10000}}, resumes: 1}
	db, d, id := rangeQueue(t, a)
	runBatch(t, d, "worker", []string{id})

	stored, entry := downloadedFile(t, db, id)
	if !bytes.Equal(stored, content) {
		t.Errorf("stored file has %d bytes that differ from the %d byte file", len(stored), len(content))
	}
	// The checksum covers the bytes of all three streams.
	if entry.LocalChecksum != checksum(content) || entry.Progress != int64(len(content)) {
		t.Errorf("entry = checksum %s, %d bytes; want %s, %d", entry.LocalChecksum, entry.Progress, checksum(content), len(content))
	}
	// What happened stays on record: the last attempt continued 25000 bytes
	// and its own stream was cut and continued once.
	if entry.ResumedFrom != 25000 || entry.StreamResumes != 1 {
		t.Errorf("entry = continued from %d, %d stream resumes; want 25000 and 1", entry.ResumedFrom, entry.StreamResumes)
	}
	want := []sources.ResumePoint{{}, {Offset: 15000, Validator: bddsETag}, {Offset: 25000, Validator: bddsETag}}
	if got := a.requests(); !slices.Equal(got, want) {
		t.Errorf("requests = %+v, want %+v", got, want)
	}
}

func TestAttemptProgress(t *testing.T) {
	const gb = 1 << 30
	cases := []struct {
		name string
		att  attempt
		want bool
	}{
		// A 2 GB file reset after 30 minutes at 1.6 GB, as measured.
		{"measured cut", attempt{total: 2 * gb, partial: 1600 << 20}, true},
		{"continued by 5 percent", attempt{total: 2 * gb, resumedFrom: 1600 << 20, partial: 1600<<20 + 2*gb/20}, true},
		{"continued by less", attempt{total: 2 * gb, resumedFrom: 1600 << 20, partial: 1600<<20 + 2*gb/20 - 1}, false},
		{"nothing kept", attempt{total: 2 * gb, resumedFrom: 0, partial: 0, size: 1600 << 20}, false},
		{"size unknown, one megabyte", attempt{partial: 1 << 20}, true},
		{"size unknown, less", attempt{partial: 1<<20 - 1}, false},
		{"small file", attempt{total: 406624, partial: 150000}, false},
	}
	for _, c := range cases {
		if got := c.att.progressed(); got != c.want {
			t.Errorf("%s: progressed = %v, want %v", c.name, got, c.want)
		}
	}
}

// scaledProgress lets the small files of these tests make progress that
// does not count as an attempt.
func scaledProgress(t *testing.T) {
	t.Helper()
	floor := progressMin
	progressMin = 1000
	t.Cleanup(func() { progressMin = floor })
}

func TestQueueDoesNotCountAttemptsThatProgress(t *testing.T) {
	fastQueue(t)
	scaledProgress(t)
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag, script: []scriptedStream{{cut: 15000}, {cut: 10000}}}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	// One attempt: the file only finishes if the two cut ones do not count.
	cfg.MaxAttempts = 1
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	var mu sync.Mutex
	var kept []int64
	d.OnAttempt = func(r AttemptResult) {
		mu.Lock()
		defer mu.Unlock()
		if r.Outcome == OutcomeRetrying && r.Uncounted {
			kept = append(kept, r.KeptBytes)
		}
	}
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if stored, _ := downloadedFile(t, db, ids[0]); !bytes.Equal(stored, content) {
		t.Errorf("stored file has %d bytes that differ from the %d byte file", len(stored), len(content))
	}
	if !slices.Equal(kept, []int64{15000, 25000}) {
		t.Errorf("uncounted attempts kept %v bytes, want 15000 and 25000", kept)
	}
}

// endlessAdapter stands in for a source whose file never ends: every stream
// delivers some bytes and is then cut.
type endlessAdapter struct {
	mockAdapter
	perStream int
	calls     atomic.Int32
}

func (a *endlessAdapter) DownloadFileFrom(_ context.Context, _ sources.FileInfo, from sources.ResumePoint, w io.Writer, _ sources.ProgressFunc, _ sources.CheckpointFunc) (sources.ResumeResult, error) {
	a.calls.Add(1)
	if _, err := w.Write(bytes.Repeat([]byte("x"), a.perStream)); err != nil {
		return sources.ResumeResult{}, err
	}
	return sources.ResumeResult{Next: sources.ResumePoint{Offset: from.Offset + int64(a.perStream), Validator: bddsETag}}, errStreamReset
}

func TestQueueGivesUpFileThatNeverFinishes(t *testing.T) {
	cases := []struct {
		name      string
		perStream int
		streams   int32
		uncounted int
	}{
		// A byte per stream is no progress: both attempts count.
		{"trickle", 1, 2, 0},
		// Streams that each add more than the floor (scaled down here) do
		// not count, up to twenty times; then the two attempts are used up.
		{"progress without end", 2000, 22, 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fastQueue(t)
			if c.uncounted > 0 {
				scaledProgress(t)
			}
			db, registry, hooksManager, cfg := setupTestEnv(t)
			cfg.MaxConcurrent, cfg.MaxAttempts = 1, 2
			a := &endlessAdapter{perStream: c.perStream}
			registry.Register(a)
			ids := seedFiles(t, db, 1)
			d := New(db, registry, hooksManager, cfg)
			if _, err := d.Enqueue(ids, "cli"); err != nil {
				t.Fatal(err)
			}
			runBatch(t, d, "worker", ids)

			job := jobsByState(t, db)[ids[0]]
			if job.State != database.JobFailed || job.Attempts != 2 || job.UncountedAttempts != c.uncounted || a.calls.Load() != c.streams {
				t.Errorf("job = %s, attempts %d, uncounted %d after %d streams; want failed, 2, %d after %d",
					job.State, job.Attempts, job.UncountedAttempts, a.calls.Load(), c.uncounted, c.streams)
			}
		})
	}
}

func TestPartialFileOfReplacedContentIsDiscarded(t *testing.T) {
	// The file that replaces the first one is shorter than what was stored.
	replaced := bytes.Repeat([]byte("replaced "), 1000)
	cases := []struct {
		name   string
		script []scriptedStream
		want   []sources.ResumePoint
	}{
		// BDDS replaces the file between two attempts.
		{"between attempts", []scriptedStream{{cut: 30000}}, []sources.ResumePoint{{}, {Offset: 30000, Validator: bddsETag}, {}}},
		// It replaces the file while a stream of the second attempt runs:
		// the attempt has already added bytes when the source refuses.
		{"within an attempt", []scriptedStream{{cut: 30000}, {rejectAfter: 5000}}, []sources.ResumePoint{{}, {Offset: 30000, Validator: bddsETag}, {}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fastQueue(t)
			a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, script: c.script}
			cuts := 0
			a.afterCut = func() {
				if cuts++; cuts == len(c.script) {
					a.replace(replaced, bddsOtherETag)
				}
			}
			db, d, id := rangeQueue(t, a)
			runBatch(t, d, "worker", []string{id})

			stored, entry := downloadedFile(t, db, id)
			if !bytes.Equal(stored, replaced) || entry.LocalChecksum != checksum(replaced) {
				t.Errorf("stored file (%d bytes, %s) is not the replaced file (%d bytes, %s)", len(stored), entry.LocalChecksum, len(replaced), checksum(replaced))
			}
			if entry.Progress != int64(len(replaced)) || entry.ResumedFrom != 0 {
				t.Errorf("entry = %d bytes, continued from %d; want %d bytes from zero", entry.Progress, entry.ResumedFrom, len(replaced))
			}
			if got := a.requests(); !slices.Equal(got, c.want) {
				t.Errorf("requests = %+v, want the resume rejected and the file downloaded from zero: %+v", got, c.want)
			}
		})
	}
}

func TestPartialFileLeftByDeadProcess(t *testing.T) {
	content := fileContent("epo-bdds ")
	size := int64(len(content))
	at := func(offset int64) sources.ResumePoint {
		return sources.ResumePoint{Offset: offset, Validator: bddsETag}
	}
	cases := []struct {
		name   string
		stored []byte
		record sources.ResumePoint
		want   sources.ResumePoint
	}{
		{"no record: start from zero", content[:15000], sources.ResumePoint{}, sources.ResumePoint{}},
		{"record beyond the file: start from zero", content[:15000], at(20000), sources.ResumePoint{}},
		{"record without ETag: start from zero", content[:15000], sources.ResumePoint{Offset: 15000}, sources.ResumePoint{}},
		// Killed while the next stream was being written; what it wrote
		// after the record is longer than the rest of the file.
		{"bytes after the record: cut back to it", append(slices.Clone(content[:36000]), bytes.Repeat([]byte("torn "), 1000)...), at(36000), at(36000)},
		// Killed after the last byte, before the file was moved: the source
		// confirms the file and nothing is downloaded again.
		{"complete file: finished", content, at(size), at(size)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &rangeAdapter{content: content, etag: bddsETag}
			db, d, id := rangeQueue(t, a)
			leavePartial(t, partialPath(t, db, d, id), c.stored, c.record)

			if err := d.Download(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			stored, entry := downloadedFile(t, db, id)
			if !bytes.Equal(stored, content) || entry.LocalChecksum != checksum(content) || entry.Progress != size {
				t.Errorf("stored file (%d bytes, %s, entry %d) is not the file (%s)", len(stored), entry.LocalChecksum, entry.Progress, checksum(content))
			}
			if got := a.requests(); len(got) != 1 || got[0] != c.want {
				t.Errorf("requests = %+v, want one from %+v", got, c.want)
			}
		})
	}
}

func TestFailedAttemptKeepsOnlyWhatCanBeContinued(t *testing.T) {
	content := fileContent("epo-bdds ")
	cases := []struct {
		name   string
		script []scriptedStream
		size   int64
		record sources.ResumePoint
	}{
		{"cut stream: kept with its record", []scriptedStream{{cut: 15000}}, 15000, sources.ResumePoint{Offset: 15000, Validator: bddsETag}},
		// The adapter names a resume point that is not where the file ends:
		// nothing tells which bytes are good.
		{"resume point that does not match the file: discarded", []scriptedStream{{cut: 15000, wrongNext: true}}, -1, sources.ResumePoint{}},
		// The source sent no ETag: nothing would tell the next attempt
		// that the file was replaced.
		{"no ETag: discarded", []scriptedStream{{cut: 15000, noETag: true}}, -1, sources.ResumePoint{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &rangeAdapter{content: content, etag: bddsETag, script: c.script}
			db, d, id := rangeQueue(t, a)
			// An attempt that died while it wrote its record left this.
			unfinished := partialPath(t, db, d, id) + resumeSuffix + newSuffix
			leavePartial(t, partialPath(t, db, d, id), nil, sources.ResumePoint{})
			if err := os.WriteFile(unfinished, []byte(`{"Offset":150`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := d.Download(context.Background(), id); !errors.Is(err, errStreamReset) {
				t.Fatalf("Download = %v, want the stream reset", err)
			}
			if size, record := leftPartial(t, partialPath(t, db, d, id)); size != c.size || record != c.record {
				t.Errorf("left on disk: %d bytes, record %+v; want %d bytes, record %+v", size, record, c.size, c.record)
			}
		})
	}
}

func TestFailureBeforeTheSourceAnswersKeepsPartialFile(t *testing.T) {
	fastQueue(t)
	content := fileContent("epo-bdds ")
	// The second attempt cannot connect: it changes nothing, and the third
	// continues under the same ETag.
	a := &rangeAdapter{content: content, etag: bddsETag, script: []scriptedStream{{cut: 15000}, {fail: true}}}
	db, d, id := rangeQueue(t, a)
	runBatch(t, d, "worker", []string{id})

	if stored, entry := downloadedFile(t, db, id); !bytes.Equal(stored, content) || entry.LocalChecksum != checksum(content) {
		t.Errorf("stored file (%d bytes, %s) is not the file (%s)", len(stored), entry.LocalChecksum, checksum(content))
	}
	at := sources.ResumePoint{Offset: 15000, Validator: bddsETag}
	if got := a.requests(); !slices.Equal(got, []sources.ResumePoint{{}, at, at}) {
		t.Errorf("requests = %+v, want the third to continue where the first stopped", got)
	}
}

// heldDownload queues one file whose second stream is held open after
// another 10000 bytes; the first one was cut at 15000.
func heldDownload(t *testing.T) (*database.DB, *Downloader, *rangeAdapter, string, context.CancelCauseFunc) {
	t.Helper()
	fastQueue(t)
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, held: make(chan struct{}),
		script: []scriptedStream{{cut: 15000}, {cut: 10000, hold: true}}}
	db, d, id := rangeQueue(t, a)
	stop := startWorkers(t, d, "worker")
	<-a.held
	return db, d, a, id, stop
}

func TestShutdownKeepsPartialFile(t *testing.T) {
	db, d, _, id, stop := heldDownload(t)
	partial := partialPath(t, db, d, id)
	// While the second attempt runs, the job tells nothing of the first
	// one's cut, and the file on disk is ahead of its record.
	if job := jobsByState(t, db)[id]; job.State != database.JobRunning || job.CutBytes != 0 || job.CutSeconds != 0 || job.StreamCuts != 1 {
		t.Errorf("running job = %+v, want the last cut cleared while an attempt runs", job)
	}
	stop(ErrShutdown)

	want := sources.ResumePoint{Offset: 25000, Validator: bddsETag}
	if size, record := leftPartial(t, partial); size != 25000 || record != want {
		t.Errorf("left on disk: %d bytes, record %+v; want the 25000 bytes kept with their record", size, record)
	}
	if job := jobsByState(t, db)[id]; job.State != database.JobQueued || job.Attempts != 1 {
		t.Errorf("job = %+v, want it queued again with only the first attempt counted", job)
	}
}

func TestUserCancelRemovesPartialFile(t *testing.T) {
	db, d, _, id, _ := heldDownload(t)
	partial := partialPath(t, db, d, id)
	if err := d.Cancel(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(jobsByState(t, db)) == 0 })
	if size, record := leftPartial(t, partial); size != -1 || record != (sources.ResumePoint{}) {
		t.Errorf("left after the cancel: %d bytes, record %+v; want nothing", size, record)
	}
}

// heldUntilShutdown is heldDownload with the shutdown in the test's hands:
// shutdown does not wait, stopped is closed when the workers have ended.
func heldUntilShutdown(t *testing.T) (db *database.DB, d *Downloader, a *rangeAdapter, id string, shutdown func(), stopped chan struct{}) {
	t.Helper()
	fastQueue(t)
	a = &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, held: make(chan struct{}),
		script: []scriptedStream{{cut: 15000}, {cut: 10000, hold: true}}}
	db, d, id = rangeQueue(t, a)
	ctx, cancel := context.WithCancelCause(context.Background())
	stopped = make(chan struct{})
	go func() { d.RunWorkers(ctx, "worker", nil); close(stopped) }()
	shutdown = func() { cancel(ErrShutdown) }
	t.Cleanup(func() { shutdown(); <-stopped })
	<-a.held
	return db, d, a, id, shutdown, stopped
}

func TestUserCancelHoldsWhenShutdownFollows(t *testing.T) {
	db, d, a, id, shutdown, stopped := heldUntilShutdown(t)
	partial := partialPath(t, db, d, id)
	// The process is told to shut down while the cancel is carried out:
	// after the stream ended, before the worker settles the job.
	a.afterCut = shutdown
	if err := d.Cancel(id); err != nil {
		t.Fatal(err)
	}
	<-stopped
	if jobs := jobsByState(t, db); len(jobs) != 0 {
		t.Errorf("jobs = %+v, want the cancelled job removed and not queued again", jobs)
	}
	if size, record := leftPartial(t, partial); size != -1 || record != (sources.ResumePoint{}) {
		t.Errorf("left after the cancel: %d bytes, record %+v; want nothing", size, record)
	}
}

func TestCancelAfterShutdownBeganSaysSo(t *testing.T) {
	db, d, a, id, shutdown, stopped := heldUntilShutdown(t)
	partial := partialPath(t, db, d, id)
	// The cancel arrives while the interrupted download is still
	// registered. It is not carried out, and says so; what the service
	// does then, the request to whoever runs the job, stays with the job.
	var cancelErr, requestErr error
	a.afterCut = func() {
		cancelErr = d.Cancel(id)
		_, requestErr = d.RequestCancel(id)
	}
	shutdown()
	<-stopped
	if !errors.Is(cancelErr, ErrDownloadStopping) || requestErr != nil {
		t.Fatalf("Cancel = %v, RequestCancel = %v; want the cancel refused as too late and the request taken", cancelErr, requestErr)
	}
	want := sources.ResumePoint{Offset: 25000, Validator: bddsETag}
	if size, record := leftPartial(t, partial); size != 25000 || record != want {
		t.Errorf("left on disk: %d bytes, record %+v; want what the shutdown keeps", size, record)
	}
	if job := jobsByState(t, db)[id]; job.State != database.JobQueued || !job.CancelRequested {
		t.Fatalf("job = %+v, want it queued again with the cancel request", job)
	}
	// The next worker that comes across the job carries the cancel out.
	if job, err := d.claim("worker2", nil, nil); err != nil || job != nil {
		t.Fatalf("claim = %+v, %v; want the cancelled job dropped", job, err)
	}
	if size, _ := leftPartial(t, partial); size != -1 || len(jobsByState(t, db)) != 0 {
		t.Errorf("partial file of %d bytes, jobs %+v; want nothing left of the cancelled download", size, jobsByState(t, db))
	}
}

func TestNewRequestSupersedesCancelThatWasNotCarriedOut(t *testing.T) {
	content := fileContent("epo-bdds ")
	at := sources.ResumePoint{Offset: 15000, Validator: bddsETag}
	expired := time.Now().UTC().Add(-time.Minute)
	held := time.Now().UTC().Add(time.Minute)
	cases := []struct {
		name string
		job  database.DownloadJob
		// superseded tells that the new request clears the cancel.
		superseded bool
	}{
		// The process shut down before its worker saw the cancel request.
		{"job given back by a shutdown", database.DownloadJob{State: database.JobQueued, CancelRequested: true}, true},
		{"job waiting for its retry", database.DownloadJob{State: database.JobRetrying, Attempts: 1, CancelRequested: true}, true},
		// The process was killed before its worker saw it.
		{"job of a process that died", database.DownloadJob{State: database.JobRunning, Attempts: 1, ClaimedBy: "dead-process", LeaseUntil: &expired, CancelRequested: true}, true},
		// A running download is being cancelled: that is not undone.
		{"job that is running", database.DownloadJob{State: database.JobRunning, Attempts: 1, ClaimedBy: "other-process", LeaseUntil: &held, CancelRequested: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fastQueue(t)
			db, registry, hooksManager, cfg := setupTestEnv(t)
			a := &rangeAdapter{content: content, etag: bddsETag}
			registry.Register(a)
			id := seedFiles(t, db, 1)[0]
			d := New(db, registry, hooksManager, cfg)
			c.job.FileID, c.job.MaxAttempts, c.job.NextAttemptAt, c.job.Version = id, 3, expired, 7
			if err := db.Create(&c.job).Error; err != nil {
				t.Fatal(err)
			}
			leavePartial(t, partialPath(t, db, d, id), content[:15000], at)

			// The user asks for the file again before any worker ran.
			if _, err := d.Enqueue([]string{id}, "cli"); err != nil {
				t.Fatal(err)
			}
			job := jobsByState(t, db)[id]
			if !c.superseded {
				if !job.CancelRequested || job.Version != 7 {
					t.Errorf("job = %+v, want the cancel of the running download left as it is", job)
				}
				return
			}
			// The version tells a worker that read the job with the
			// cancel request that it is no longer the job to drop.
			if job.CancelRequested || job.Version != 8 {
				t.Fatalf("job = %+v, want the cancel request cleared under a new version", job)
			}
			runBatch(t, d, "worker", []string{id})
			if stored, _ := downloadedFile(t, db, id); !bytes.Equal(stored, content) {
				t.Errorf("stored file has %d bytes that differ from the %d byte file", len(stored), len(content))
			}
			if got := a.requests(); len(got) != 1 || got[0] != at {
				t.Errorf("requests = %+v, want the partial file continued from %+v", got, at)
			}
		})
	}
}

func TestWorkerThatLostItsJobLeavesPartialFile(t *testing.T) {
	db, d, _, id, _ := heldDownload(t)
	partial := partialPath(t, db, d, id)
	// Another worker took the job over (the lease had expired).
	db.Model(&database.DownloadJob{}).Where("file_id = ?", id).Update("claimed_by", "new-worker")
	waitFor(t, func() bool { return !d.IsActive(id) })

	// The old worker neither removed the file nor moved the record to its
	// own offset: both are the new owner's.
	want := sources.ResumePoint{Offset: 15000, Validator: bddsETag}
	if size, record := leftPartial(t, partial); size != 25000 || record != want {
		t.Errorf("left on disk: %d bytes, record %+v; want the file untouched and the record still at 15000", size, record)
	}
}

func TestPartialFileIsHeldByOneDownload(t *testing.T) {
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	leavePartial(t, partial, content[:10000], sources.ResumePoint{Offset: 10000, Validator: bddsETag})

	// A worker in another process lost its lease while it was paused, and
	// still has the file open at 20000 bytes.
	stale, err := openPartial(partial, true)
	if err != nil || stale.from.Offset != 10000 {
		t.Fatalf("openPartial = %+v, %v", stale, err)
	}
	if _, err := stale.f.WriteAt(content[10000:20000], 10000); err != nil {
		t.Fatal(err)
	}

	// The worker that took the job over does not touch the file: its
	// attempt is put off and does not count.
	if err := d.Download(context.Background(), id); !errors.Is(err, ErrDownloadInProgress) {
		t.Fatalf("Download = %v, want it refused while the file is held", err)
	}
	var entries int64
	db.Model(&database.DownloadEntry{}).Count(&entries)
	if len(a.requests()) != 0 || entries != 0 {
		t.Errorf("requests = %d, entries = %d; want no download made", len(a.requests()), entries)
	}
	removePartial(partial)
	if size, _ := leftPartial(t, partial); size != 20000 {
		t.Errorf("partial file = %d bytes after a removal while it is held, want its 20000 untouched", size)
	}

	// The stale worker wakes up, its stream breaks and it records where.
	if err := stale.keep(sources.ResumePoint{Offset: 20000, Validator: bddsETag}); err != nil {
		t.Fatal(err)
	}
	stale.close()

	// Now the file is free, and what is taken as good is the file's start.
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	stored, entry := downloadedFile(t, db, id)
	if !bytes.Equal(stored, content) || entry.LocalChecksum != checksum(content) || entry.ResumedFrom != 20000 {
		t.Errorf("stored file (%d bytes, %s, continued from %d) is not the file continued from 20000", len(stored), entry.LocalChecksum, entry.ResumedFrom)
	}
}

func TestRehashStopsWithContext(t *testing.T) {
	content := fileContent("epo-bdds ")
	partial := filepath.Join(t.TempDir(), "file.zip"+partialSuffix)
	leavePartial(t, partial, content, sources.ResumePoint{Offset: int64(len(content)), Validator: bddsETag})
	p, err := openPartial(partial, true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.rehash(ctx, sha256.New()); !errors.Is(err, context.Canceled) {
		t.Errorf("rehash under a cancelled context = %v, want it stopped", err)
	}
	h := sha256.New()
	if _, err := p.f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if err := p.rehash(context.Background(), h); err != nil || "sha256:"+hex.EncodeToString(h.Sum(nil)) != checksum(content) {
		t.Errorf("rehash = %v, want the checksum of the stored bytes", err)
	}
}

func TestPartialFileIsRemovedWithItsJob(t *testing.T) {
	content := fileContent("epo-bdds ")
	at := sources.ResumePoint{Offset: 15000, Validator: bddsETag}
	expired := time.Now().UTC().Add(-time.Minute)
	held := time.Now().UTC().Add(time.Minute)
	cases := []struct {
		name string
		job  database.DownloadJob
		// act is what removes the job, or tries to.
		act  func(t *testing.T, d *Downloader, id string)
		gone bool
	}{
		{"waiting job removed", database.DownloadJob{State: database.JobRetrying, Attempts: 1}, func(t *testing.T, d *Downloader, id string) {
			if n, err := d.RemoveJobs([]string{id}); err != nil || n != 1 {
				t.Fatalf("RemoveJobs = %d, %v", n, err)
			}
		}, true},
		{"running job is not removed", database.DownloadJob{State: database.JobRunning, Attempts: 1, ClaimedBy: "other-process", LeaseUntil: &held}, func(t *testing.T, d *Downloader, id string) {
			if n, err := d.RemoveJobs([]string{id}); err != nil || n != 0 {
				t.Fatalf("RemoveJobs = %d, %v", n, err)
			}
		}, false},
		{"cancel of a job whose process died", database.DownloadJob{State: database.JobRunning, Attempts: 1, ClaimedBy: "dead-process", LeaseUntil: &expired}, func(t *testing.T, d *Downloader, id string) {
			if running, err := d.RequestCancel(id); err != nil || !running {
				t.Fatalf("RequestCancel = %v, %v", running, err)
			}
		}, true},
		{"cancelled while its process was dying", database.DownloadJob{State: database.JobRunning, Attempts: 1, ClaimedBy: "dead-process", LeaseUntil: &expired, CancelRequested: true}, func(t *testing.T, d *Downloader, id string) {
			if job, err := d.claim("worker", nil, nil); err != nil || job != nil {
				t.Fatalf("claim = %+v, %v; want the cancelled job dropped", job, err)
			}
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, registry, hooksManager, cfg := setupTestEnv(t)
			registry.Register(&rangeAdapter{content: content, etag: bddsETag})
			id := seedFiles(t, db, 1)[0]
			d := New(db, registry, hooksManager, cfg)
			c.job.FileID, c.job.MaxAttempts, c.job.NextAttemptAt = id, 3, expired
			if err := db.Create(&c.job).Error; err != nil {
				t.Fatal(err)
			}
			partial := partialPath(t, db, d, id)
			leavePartial(t, partial, content[:15000], at)
			if c.gone {
				// An attempt that died while it wrote its record left this.
				if err := os.WriteFile(partial+resumeSuffix+newSuffix, []byte(`{"Offset":150`), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			c.act(t, d, id)
			size, record := leftPartial(t, partial)
			if c.gone && (size != -1 || record != (sources.ResumePoint{})) {
				t.Errorf("left on disk: %d bytes, record %+v; want nothing", size, record)
			}
			if !c.gone && (size != 15000 || record != at) {
				t.Errorf("left on disk: %d bytes, record %+v; want the partial file of the running job kept", size, record)
			}
		})
	}
}

func TestStreamCutIsToldApartWhileRetrying(t *testing.T) {
	fastQueue(t)
	// Long enough for the test to see the job waiting for its retry.
	retryBaseDelay = time.Hour
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, script: []scriptedStream{{cut: 15000}}}
	db, d, id := rangeQueue(t, a)
	startWorkers(t, d, "worker")
	waitFor(t, func() bool { return jobsByState(t, db)[id].State == database.JobRetrying })

	job := jobsByState(t, db)[id]
	if job.StreamCuts != 1 || job.CutBytes != 15000 || job.Attempts != 1 || job.UncountedAttempts != 0 {
		t.Errorf("job = %+v, want one counted attempt cut at 15000 bytes", job)
	}
	if counts, err := d.QueueCounts(); err != nil || counts.Retrying != 1 || counts.RetryingAfterCut != 1 {
		t.Errorf("queue counts = %+v, %v; want the retry told apart as following a stream cut", counts, err)
	}
}

func TestCutsOfResumingSourceLeaveItsBound(t *testing.T) {
	fastQueue(t)
	scaledLimits(t)
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxConcurrent, cfg.MaxAttempts = 4, 5
	// Four files next to each other, every stream cut after the same time,
	// one of them after its file was replaced: for a source that loses the
	// bytes of a cut stream this is a time limit that lowers its bound.
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag,
		script: []scriptedStream{{cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}, {cut: 1000}}}
	var cuts atomic.Int32
	a.afterCut = func() {
		time.Sleep(200 * time.Millisecond)
		if cuts.Add(1) == 6 {
			a.replace(fileContent("replaced "), bddsOtherETag)
		}
	}
	registry.Register(a)
	ids := seedFiles(t, db, 4)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if jobs := jobsByState(t, db); len(jobs) != 0 {
		t.Fatalf("jobs left: %+v, want every file downloaded", jobs)
	}
	if limits := d.SourceLimits(); len(limits) != 0 || d.limits.state("mock").max != 4 {
		t.Errorf("source limits = %+v, bound = %d; want a source that continues its downloads left at 4", limits, d.limits.state("mock").max)
	}
}

func TestRetryWithoutResumeStartsFromZero(t *testing.T) {
	fastQueue(t)
	db, registry, hooksManager, cfg := setupTestEnv(t)
	// A source without range support: the first stream breaks midway.
	streams := 0
	a := &mockAdapter{downloadFunc: func(_ context.Context, _ sources.FileInfo, w io.Writer, _ sources.ProgressFunc) error {
		streams++
		if streams == 1 {
			_, _ = io.WriteString(w, "test content and more")
			return errStreamReset
		}
		_, err := io.WriteString(w, "test content")
		return err
	}}
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	// A record left by a version of the source that could resume is not
	// used either.
	leavePartial(t, partialPath(t, db, d, ids[0]), []byte("stale"), sources.ResumePoint{Offset: 5, Validator: bddsETag})
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	stored, entry := downloadedFile(t, db, ids[0])
	if string(stored) != "test content" || entry.LocalChecksum != checksum([]byte("test content")) || entry.ResumedFrom != 0 {
		t.Errorf("stored file = %q (%s), want the second stream only", stored, entry.LocalChecksum)
	}
}

func TestProgressAfterRestartCountsFromZero(t *testing.T) {
	fastQueue(t)
	scaledProgress(t)
	replaced := bytes.Repeat([]byte("replaced "), 1000)
	// 30000 bytes are stored when BDDS replaces the file. The second
	// attempt starts the new file from zero and is cut at 5000 bytes: that
	// is progress on the new file, though less than was stored before.
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag,
		script: []scriptedStream{{cut: 30000}, {rejectAfter: 5000}, {cut: 5000}}}
	cuts := 0
	a.afterCut = func() {
		if cuts++; cuts == 2 {
			a.replace(replaced, bddsOtherETag)
		}
	}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	// One attempt: the file only finishes if neither cut attempt counts.
	cfg.MaxAttempts = 1
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if jobs := jobsByState(t, db); len(jobs) != 0 {
		t.Fatalf("job left: %+v, want the file downloaded", jobs[ids[0]])
	}
	if stored, entry := downloadedFile(t, db, ids[0]); !bytes.Equal(stored, replaced) || entry.ResumedFrom != 5000 {
		t.Errorf("stored %d bytes continued from %d, want the replaced file continued from 5000", len(stored), entry.ResumedFrom)
	}
}

func TestAttemptWithoutETagCounts(t *testing.T) {
	fastQueue(t)
	scaledProgress(t)
	// 15000 bytes arrive before the cut, but without an ETag they cannot
	// be continued: no progress, the attempt counts.
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, script: []scriptedStream{{cut: 15000, noETag: true}}}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxAttempts = 1
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	job := jobsByState(t, db)[ids[0]]
	if job.State != database.JobFailed || job.Attempts != 1 || job.UncountedAttempts != 0 {
		t.Errorf("job = %s, attempts %d, uncounted %d; want failed after its one counted attempt", job.State, job.Attempts, job.UncountedAttempts)
	}
	if size, _ := leftPartial(t, partialPath(t, db, d, ids[0])); size != -1 {
		t.Errorf("partial file of %d bytes kept, want nothing that cannot be continued", size)
	}
}

func TestDownloadTimeoutHoldsForTheAttempt(t *testing.T) {
	// The second attempt is refused by the source after 5000 bytes, then
	// starts from zero on a stream that never ends. The restarted transfer
	// runs under the deadline the attempt began with, not under a new one.
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, held: make(chan struct{}),
		script: []scriptedStream{{cut: 30000}, {rejectAfter: 5000}, {cut: 1000, hold: true}}}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.DownloadTimeout = 1
	registry.Register(a)
	id := seedFiles(t, db, 1)[0]
	d := New(db, registry, hooksManager, cfg)
	if err := d.Download(context.Background(), id); !errors.Is(err, errStreamReset) {
		t.Fatalf("first attempt = %v, want the stream reset", err)
	}

	err := d.Download(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "BULK_LOADER_DOWNLOAD_TIMEOUT") {
		t.Fatalf("second attempt = %v, want it stopped by the download timeout", err)
	}
	// What the source saw: each attempt has its own deadline, the two
	// transfers of the second attempt share one.
	a.mu.Lock()
	deadlines := slices.Clone(a.deadlines)
	a.mu.Unlock()
	if len(deadlines) != 3 || deadlines[1].IsZero() || !deadlines[2].Equal(deadlines[1]) || !deadlines[1].After(deadlines[0]) {
		t.Errorf("deadlines of the transfers = %v, want the restarted one to end with its attempt", deadlines)
	}
	// What the restarted stream stored is kept for the next attempt.
	want := sources.ResumePoint{Offset: 1000, Validator: bddsETag}
	if size, record := leftPartial(t, partialPath(t, db, d, id)); size != 1000 || record != want {
		t.Errorf("left on disk: %d bytes, record %+v; want 1000 bytes with their record", size, record)
	}
}

// betweenOpenAndLock runs f once, the next time a partial file has been
// opened by removePartial (existing) or by a download and is not locked yet.
func betweenOpenAndLock(t *testing.T, existing bool, f func()) {
	t.Helper()
	once := func() {
		hookPartialOpened, hookExistingOpened = nil, nil
		f()
	}
	if existing {
		hookExistingOpened = once
	} else {
		hookPartialOpened = once
	}
	t.Cleanup(func() { hookPartialOpened, hookExistingOpened = nil, nil })
}

func TestRemovePartialLeavesFileOfAnotherDownload(t *testing.T) {
	content := fileContent("epo-bdds ")
	record := sources.ResumePoint{Offset: 10000, Validator: bddsETag}
	for _, again := range []bool{false, true} {
		name := "download completed meanwhile"
		if again {
			name = "completed and downloaded anew meanwhile"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "file.zip")
			path := dst + partialSuffix
			running, err := openPartial(path, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := running.f.Write(content); err != nil {
				t.Fatal(err)
			}
			// The file is cancelled; before removePartial has the lock, the
			// download completes, and in the second case a new download of
			// the file gets as far as its first record.
			var next *partial
			betweenOpenAndLock(t, true, func() {
				if err := running.complete(dst, int64(len(content))); err != nil {
					t.Fatal(err)
				}
				if !again {
					return
				}
				if next, err = openPartial(path, true); err != nil {
					t.Fatal(err)
				}
				if _, err := next.f.Write(content[:10000]); err != nil {
					t.Fatal(err)
				}
				if err := next.keep(record); err != nil {
					t.Fatal(err)
				}
			})
			removePartial(path)

			if stored, err := os.ReadFile(dst); err != nil || !bytes.Equal(stored, content) {
				t.Errorf("completed file has %d bytes (%v), want its %d untouched", len(stored), err, len(content))
			}
			if again {
				if size, at := leftPartial(t, path); size != 10000 || at != record {
					t.Errorf("new partial file: %d bytes, record %+v; want its 10000 bytes and record untouched", size, at)
				}
				next.close()
			}
		})
	}

	// The same, left to chance for a second.
	dir := t.TempDir()
	dst := filepath.Join(dir, "file.zip")
	path := dst + partialSuffix
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				removePartial(path)
			}
		}
	}()
	completed, damaged := 0, 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		p, err := openPartial(path, true)
		if errors.Is(err, errPartialBusy) {
			continue // the remover holds it for an instant
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.f.Write(content[:4096]); err != nil {
			t.Fatal(err)
		}
		if err := p.complete(dst, 4096); err != nil {
			damaged++
			continue
		}
		completed++
		if info, err := os.Stat(dst); err != nil || info.Size() != 4096 {
			damaged++
		}
		_ = os.Remove(dst)
	}
	close(stop)
	<-stopped
	if damaged > 0 || completed == 0 {
		t.Errorf("%d of %d completed files were emptied or lost by a removal of the partial file", damaged, completed)
	}
}

func TestOpenPartialAfterFileWasRemoved(t *testing.T) {
	content := fileContent("epo-bdds ")
	path := filepath.Join(t.TempDir(), "file.zip"+partialSuffix)
	failed, err := openPartial(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failed.f.Write(content[:10000]); err != nil {
		t.Fatal(err)
	}
	// The next attempt opens the file an instant before the failed one
	// discards it: what it holds then is a file without a name.
	betweenOpenAndLock(t, false, failed.discard)
	p, err := openPartial(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if same, err := atPath(p.f, path); err != nil || !same {
		t.Errorf("the opened file is not the one at its path (%v): a download written to it could not be moved in place", err)
	}
	if info, err := p.f.Stat(); err != nil || info.Size() != 0 {
		t.Errorf("opened file has %d bytes, want a new empty one", info.Size())
	}
}

func TestOpenPartialRemovesUnfinishedRecord(t *testing.T) {
	content := fileContent("epo-bdds ")
	path := filepath.Join(t.TempDir(), "file.zip"+partialSuffix)
	at := sources.ResumePoint{Offset: 10000, Validator: bddsETag}
	leavePartial(t, path, content[:15000], at)
	// The attempt died while it wrote the record for its 15000 bytes.
	unfinished := path + resumeSuffix + newSuffix
	if err := os.WriteFile(unfinished, []byte(`{"Offset":150`), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := openPartial(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if _, err := os.Stat(unfinished); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unfinished record still there (%v), want it removed", err)
	}
	if p.from != at {
		t.Errorf("continues from %+v, want the last finished record %+v", p.from, at)
	}
}

func TestWorkerWhoseJobIsGoneRemovesPartialFile(t *testing.T) {
	db, d, _, id, _ := heldDownload(t)
	partial := partialPath(t, db, d, id)
	// The job is removed under the running download, as a cancel does that
	// finds the job's lease expired.
	db.Where("file_id = ?", id).Delete(&database.DownloadJob{})
	waitFor(t, func() bool { return !d.IsActive(id) })
	waitFor(t, func() bool { size, _ := leftPartial(t, partial); return size == -1 })
	if _, record := leftPartial(t, partial); record != (sources.ResumePoint{}) {
		t.Errorf("record %+v left for a file without a job, want nothing", record)
	}
}

func TestExpiredLeaseOfOwnDownloadIsRenewed(t *testing.T) {
	db, d, _, id, _ := heldDownload(t)
	before := jobsByState(t, db)[id]
	// The process was suspended, or the database did not answer, for
	// longer than a lease lasts: the job looks abandoned to the other
	// workers of this process, which claim under the same owner name.
	expired := time.Now().UTC().Add(-time.Minute)
	db.Model(&database.DownloadJob{}).Where("file_id = ?", id).Update("lease_until", expired)
	waitFor(t, func() bool {
		lease := jobsByState(t, db)[id].LeaseUntil
		return lease != nil && lease.After(time.Now())
	})

	after := jobsByState(t, db)[id]
	if after.State != database.JobRunning || after.Version != before.Version || after.Attempts != before.Attempts || !d.IsActive(id) {
		t.Errorf("job = %s, version %d (was %d), attempts %d (was %d), active %v; want the running download left alone and its lease renewed",
			after.State, after.Version, before.Version, after.Attempts, before.Attempts, d.IsActive(id))
	}
	d.limits.mu.Lock()
	streams := len(d.limits.state("mock").streams)
	d.limits.mu.Unlock()
	if streams != 1 {
		t.Errorf("downloads of the source known to the limiter = %d, want 1", streams)
	}
}

// scaledBusyWait shortens how long a held file is waited for.
func scaledBusyWait(t *testing.T, giveUpAfter time.Duration) {
	t.Helper()
	maxDelay, giveUp := busyMaxDelay, busyGiveUpAfter
	busyMaxDelay, busyGiveUpAfter = 40*time.Millisecond, giveUpAfter
	t.Cleanup(func() { busyMaxDelay, busyGiveUpAfter = maxDelay, giveUp })
}

func TestQueueWaitsForHeldPartialFile(t *testing.T) {
	fastQueue(t)
	scaledBusyWait(t, time.Hour)
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	var mu sync.Mutex
	var results []AttemptResult
	var waits []time.Duration
	d.OnAttempt = func(r AttemptResult) {
		mu.Lock()
		defer mu.Unlock()
		results = append(results, r)
		waits = append(waits, time.Until(r.NextAttemptAt))
	}
	// A worker of another process lost the job and still holds the file.
	leavePartial(t, partialPath(t, db, d, ids[0]), nil, sources.ResumePoint{})
	stale, err := openPartial(partialPath(t, db, d, ids[0]), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	startWorkers(t, d, "worker")
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(results) >= 4
	})

	// The job shows why it waits, and waiting is no attempt.
	job := jobsByState(t, db)[ids[0]]
	if job.Attempts != 0 || !strings.HasPrefix(job.LastError, "waiting since ") || !strings.Contains(job.LastError, errPartialBusy.Error()) {
		t.Errorf("job = attempts %d, last error %q; want no attempt counted and the reason for the wait", job.Attempts, job.LastError)
	}
	// It is looked at less and less often, not every poll interval.
	mu.Lock()
	first, fourth := waits[0], waits[3]
	requeued := results[0].Outcome == OutcomeRequeued
	mu.Unlock()
	if !requeued || first > 15*time.Millisecond || fourth < 30*time.Millisecond {
		t.Errorf("first wait %v, fourth %v; want the waits to grow from the poll interval of 10 ms to the 40 ms they are capped at", first, fourth)
	}

	stale.close()
	waitFor(t, func() bool { return len(jobsByState(t, db)) == 0 })
	if stored, _ := downloadedFile(t, db, ids[0]); !bytes.Equal(stored, content) {
		t.Errorf("stored file has %d bytes, want the %d of the file", len(stored), len(content))
	}
	mu.Lock()
	defer mu.Unlock()
	if last := results[len(results)-1]; last.Outcome != OutcomeDone || last.Attempt != 1 {
		t.Errorf("last result = %s at attempt %d, want the download done at its first attempt", last.Outcome, last.Attempt)
	}
}

func TestQueueGivesUpWaitingForHeldPartialFile(t *testing.T) {
	fastQueue(t)
	scaledBusyWait(t, 100*time.Millisecond)
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxAttempts = 2
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	// Whatever holds the file never lets go of it.
	leavePartial(t, partialPath(t, db, d, ids[0]), nil, sources.ResumePoint{})
	stuck, err := openPartial(partialPath(t, db, d, ids[0]), true)
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.close()
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	job := jobsByState(t, db)[ids[0]]
	if job.State != database.JobFailed || job.Attempts != 2 || !strings.Contains(job.LastError, "gave up waiting after") {
		t.Errorf("job = %s, attempts %d, last error %q; want it failed after 2 attempts that tell of the wait", job.State, job.Attempts, job.LastError)
	}
	if len(a.requests()) != 0 {
		t.Errorf("requests = %d, want none while the file is held", len(a.requests()))
	}
}

func TestRequestingFailedFileAgainStartsItsCountsAnew(t *testing.T) {
	db, registry, hooksManager, cfg := setupTestEnv(t)
	registry.Register(&rangeAdapter{})
	id := seedFiles(t, db, 1)[0]
	d := New(db, registry, hooksManager, cfg)
	// Given up after twenty attempts that did not count and five that did.
	failed := database.DownloadJob{FileID: id, State: database.JobFailed, Attempts: 5, MaxAttempts: 5, NextAttemptAt: time.Now().UTC(),
		LastError: errStreamReset.Error(), StreamCuts: 25, CutBytes: 1600 << 20, CutSeconds: 1800, UncountedAttempts: maxUncountedAttempts}
	if err := db.Create(&failed).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := d.Enqueue([]string{id}, "cli"); err != nil || n != 1 {
		t.Fatalf("Enqueue = %d, %v", n, err)
	}
	job := jobsByState(t, db)[id]
	if job.State != database.JobQueued || job.Attempts != 0 || job.UncountedAttempts != 0 || job.StreamCuts != 0 ||
		job.CutBytes != 0 || job.CutSeconds != 0 || job.LastError != "" {
		t.Errorf("job = %+v, want it queued with every count of the old request cleared", job)
	}
}

// scaledCheckpoints makes the resume record follow the small files of these
// tests.
func scaledCheckpoints(t *testing.T, every int64) {
	t.Helper()
	old := checkpointBytes
	checkpointBytes = every
	t.Cleanup(func() { checkpointBytes = old })
}

func TestKilledDownloadIsContinuedFromItsLastRecord(t *testing.T) {
	scaledCheckpoints(t, 4096)
	content := fileContent("epo-bdds ")
	// The stream arrives in pieces of 1000 bytes. When 20000 are stored
	// the process is killed: what is on disk at that instant is all that is
	// left of the attempt.
	a := &rangeAdapter{content: content, etag: bddsETag, chunk: 1000}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	var file, record []byte
	var first sources.ResumePoint
	a.onWrite = func(at int64) {
		if at == 1000 {
			_, first = leftPartial(t, partial)
		}
		if at == 20000 {
			file, _ = os.ReadFile(partial)
			record, _ = os.ReadFile(partial + resumeSuffix)
		}
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	// The record exists from the first bytes on, and follows the transfer
	// every 4096 bytes: at 1000, 6000, 11000 and 16000.
	if want := (sources.ResumePoint{Offset: 1000, Validator: bddsETag}); first != want {
		t.Errorf("record after the first write = %+v, want %+v", first, want)
	}
	var at sources.ResumePoint
	if err := json.Unmarshal(record, &at); err != nil || at != (sources.ResumePoint{Offset: 16000, Validator: bddsETag}) {
		t.Fatalf("record at the kill = %s (%v), want 16000 bytes under the ETag", record, err)
	}
	if len(file) != 20000 {
		t.Fatalf("partial file at the kill = %d bytes, want 20000", len(file))
	}

	// The next process finds exactly that: no cleanup happened.
	next := &rangeAdapter{content: content, etag: bddsETag}
	db, d, id = rangeQueue(t, next)
	partial = partialPath(t, db, d, id)
	if err := os.MkdirAll(filepath.Dir(partial), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(partial, file, 0o644), os.WriteFile(partial+resumeSuffix, record, 0o644)); err != nil {
		t.Fatal(err)
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	stored, entry := downloadedFile(t, db, id)
	if !bytes.Equal(stored, content) || entry.LocalChecksum != checksum(content) || entry.ResumedFrom != 16000 {
		t.Errorf("stored %d bytes (%s) continued from %d, want the file continued from 16000", len(stored), entry.LocalChecksum, entry.ResumedFrom)
	}
	if got := next.requests(); len(got) != 1 || got[0] != at {
		t.Errorf("requests = %+v, want one from the recorded %+v", got, at)
	}
}

func TestRecordThatCannotBeWrittenIsTriedAgainAStepLater(t *testing.T) {
	scaledCheckpoints(t, 4096)
	var logged bytes.Buffer
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag, chunk: 1000}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	// A directory in the place of the record being written makes every
	// write of a record fail, until it is removed at 7000 bytes.
	a.onCall = func(int) {
		if err := os.Mkdir(partial+resumeSuffix+newSuffix, 0o755); err != nil {
			t.Error(err)
		}
	}
	records := map[int64]sources.ResumePoint{}
	a.onWrite = func(at int64) {
		if at == 7000 {
			if err := os.Remove(partial + resumeSuffix + newSuffix); err != nil {
				t.Error(err)
			}
		}
		var record sources.ResumePoint
		if raw, err := os.ReadFile(partial + resumeSuffix); err == nil {
			if err := json.Unmarshal(raw, &record); err != nil {
				t.Errorf("resume record at %d bytes: %v", at, err)
			}
		}
		records[at] = record
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	// Tried at 1000 and at 6000, which failed, and not with every write in
	// between or after: the next one is due at 11000.
	for at := int64(1000); at <= 10000; at += 1000 {
		if records[at] != (sources.ResumePoint{}) {
			t.Errorf("record at %d bytes = %+v, want none before the next step", at, records[at])
		}
	}
	if want := (sources.ResumePoint{Offset: 11000, Validator: bddsETag}); records[11000] != want {
		t.Errorf("record at 11000 bytes = %+v, want %+v", records[11000], want)
	}
	// Two writes failed; the attempt says so once.
	if n := strings.Count(logged.String(), "Resume record not written"); n != 1 {
		t.Errorf("failure logged %d times, want once for the attempt:\n%s", n, logged.String())
	}
	if stored, _ := downloadedFile(t, db, id); !bytes.Equal(stored, content) {
		t.Errorf("stored file has %d bytes that differ from the %d byte file", len(stored), len(content))
	}
}

func TestStreamResumesOfARestartedAttemptAreSummed(t *testing.T) {
	content := fileContent("epo-bdds ")
	// The second attempt continues two cut streams before the source
	// refuses, then downloads the whole file with one more cut.
	a := &rangeAdapter{content: content, etag: bddsETag, resumes: 1,
		script: []scriptedStream{{cut: 30000}, {rejectAfter: 5000, resumes: 2}}}
	db, registry, hooksManager, cfg := setupTestEnv(t)
	registry.Register(a)
	id := seedFiles(t, db, 1)[0]
	d := New(db, registry, hooksManager, cfg)
	if err := d.Download(context.Background(), id); !errors.Is(err, errStreamReset) {
		t.Fatalf("first attempt = %v, want the stream reset", err)
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, entry := downloadedFile(t, db, id); entry.StreamResumes != 3 || entry.ResumedFrom != 0 {
		t.Errorf("entry = %d stream resumes, continued from %d; want the 3 of both transfers and 0", entry.StreamResumes, entry.ResumedFrom)
	}
}

func TestRecordIsNotAheadOfTheFile(t *testing.T) {
	scaledCheckpoints(t, 4096)
	content := fileContent("epo-bdds ")
	a := &rangeAdapter{content: content, etag: bddsETag, chunk: 1000}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	a.onWrite = func(at int64) {
		// At every instant the record names bytes that are in the file.
		size, record := leftPartial(t, partial)
		if record.Offset > size || record.Offset > at || record.Offset == 0 || record.Validator != bddsETag {
			t.Errorf("at %d bytes: record %+v, file %d bytes", at, record, size)
		}
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func TestRestartWithinAttemptInvalidatesTheRecord(t *testing.T) {
	scaledCheckpoints(t, 4096)
	replaced := bytes.Repeat([]byte("replaced "), 1000)
	// 30000 bytes are stored and on record when BDDS replaces the file;
	// the second attempt adds 5000 before the source refuses to continue.
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, chunk: 1000,
		script: []scriptedStream{{cut: 30000}, {rejectAfter: 5000}}}
	cuts := 0
	a.afterCut = func() {
		if cuts++; cuts == 2 {
			a.replace(replaced, bddsOtherETag)
		}
	}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	a.onCall = func(n int) {
		if n != 2 {
			return
		}
		// Before the first byte of the new file is written, nothing says
		// any more that the stored bytes can be continued.
		if size, record := leftPartial(t, partial); size != 0 || record != (sources.ResumePoint{}) {
			t.Errorf("before the restart writes: file %d bytes, record %+v; want an empty file without a record", size, record)
		}
	}
	var afterFirst sources.ResumePoint
	a.onWrite = func(at int64) {
		if len(a.requests()) == 3 && at == 1000 {
			_, afterFirst = leftPartial(t, partial)
		}
	}
	if err := d.Download(context.Background(), id); !errors.Is(err, errStreamReset) {
		t.Fatalf("first attempt = %v, want the stream reset", err)
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	// The record of the new file starts with its first bytes, under its
	// own ETag.
	if want := (sources.ResumePoint{Offset: 1000, Validator: bddsOtherETag}); afterFirst != want {
		t.Errorf("record after the first write of the new file = %+v, want %+v", afterFirst, want)
	}
	if stored, _ := downloadedFile(t, db, id); !bytes.Equal(stored, replaced) {
		t.Errorf("stored %d bytes, want the %d of the replaced file", len(stored), len(replaced))
	}
}

func TestInterruptedCommandKeepsPartialFile(t *testing.T) {
	// A download command without a server is stopped by a signal: its
	// context ends without a cause, unlike that of a server shutting down.
	fastQueue(t)
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, held: make(chan struct{}),
		script: []scriptedStream{{cut: 15000}, {cut: 10000, hold: true}}}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	ctx, interrupt := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { d.RunWorkers(ctx, "cli", []string{id}); close(stopped) }()
	<-a.held
	interrupt()
	<-stopped

	want := sources.ResumePoint{Offset: 25000, Validator: bddsETag}
	if size, record := leftPartial(t, partial); size != 25000 || record != want {
		t.Errorf("left on disk: %d bytes, record %+v; want the 25000 bytes kept with their record", size, record)
	}
	if job := jobsByState(t, db)[id]; job.State != database.JobQueued || job.Attempts != 1 {
		t.Errorf("job = %s, attempts %d; want it queued again with only the first attempt counted", job.State, job.Attempts)
	}
	var cancelled int64
	db.Model(&database.DownloadEntry{}).Where("status = ? AND error_message = ?", database.DownloadStatusCancelled, "interrupted by shutdown").Count(&cancelled)
	if cancelled != 1 {
		t.Errorf("entries marked as interrupted = %d, want 1", cancelled)
	}
}

func TestPointsThatCannotBeContinuedAreNotRecorded(t *testing.T) {
	scaledCheckpoints(t, 4096)
	a := &rangeAdapter{content: fileContent("epo-bdds "), etag: bddsETag, chunk: 1000, looseCheckpoints: true}
	db, d, id := rangeQueue(t, a)
	partial := partialPath(t, db, d, id)
	a.onWrite = func(at int64) {
		if _, record := leftPartial(t, partial); record != (sources.ResumePoint{}) {
			t.Errorf("at %d bytes: record %+v, want none for a point without an ETag or beside the end of the file", at, record)
		}
	}
	if err := d.Download(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}
