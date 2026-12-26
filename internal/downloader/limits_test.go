package downloader

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/internal/database"
	"github.com/patent-dev/bulk-file-loader/internal/sources"
)

// The numbers in these tests are those of a full EPO BDDS download measured
// on 2026-12-26 with a client that could not continue a broken stream:
// BULK_LOADER_MAX_CONCURRENT=8, about 7 MB/s in total however many streams
// ran, and the server resetting every stream after exactly 30 minutes, by
// which time a stream had received 1.59 to 1.61 GB. No file above about
// 1.6 GB ever finished.
const (
	measuredStreams = 8
	measuredLimit   = 30 * time.Minute
)

// errStreamReset is the error the measured resets arrived as.
var errStreamReset = errors.New("stream error: stream ID 5; INTERNAL_ERROR; received from peer")

// limiterAt returns a limiter whose clock the test moves.
func limiterAt(maxConcurrent int, t0 time.Time) (*sourceLimits, *time.Time) {
	clock := t0
	l := newSourceLimits(maxConcurrent)
	l.now = func() time.Time { return clock }
	return l, &clock
}

// cutStreams starts n streams of the source together at the clock's time and
// cuts them all after the given duration; the resets of one batch arrived
// within the same second. The clock ends where the batch ended.
func cutStreams(l *sourceLimits, clock *time.Time, source string, n int, after time.Duration) []cutVerdict {
	begin := *clock
	streams := make([]*stream, n)
	for i := range streams {
		streams[i] = l.start(source)
		l.transfers(source, streams[i])
	}
	*clock = begin.Add(after + time.Second)
	out := make([]cutVerdict, n)
	for i, st := range streams {
		lag := time.Duration(i) * 100 * time.Millisecond
		out[i] = l.cut(source, st, begin.Add(lag), begin.Add(lag+after))
		l.done(source, st)
	}
	return out
}

var morning = time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC)

func TestStreamLimitOfMeasuredRun(t *testing.T) {
	l, clock := limiterAt(measuredStreams, morning)

	// The first eight streams are reset together. They ran at the same time,
	// so one outage could have ended them all: no limit yet.
	for i, v := range cutStreams(l, clock, "epo-bdds", measuredStreams, measuredLimit) {
		if v != (cutVerdict{}) {
			t.Fatalf("first batch, stream %d: %+v, want an ordinary failure", i, v)
		}
	}

	// The workers take the next eight files, which are reset after the same
	// 30 minutes: that is a time limit. The bound is halved once for the
	// whole batch, and every stream of it will run with fewer next to it.
	second := cutStreams(l, clock, "epo-bdds", measuredStreams, measuredLimit)
	if v := second[0]; v.Limit != measuredLimit || v.Notice != cutNoticeReduced || v.Before != 8 || v.Now != 4 || !v.Better {
		t.Fatalf("second batch, first cut: %+v, want the limit found and the bound halved from 8 to 4", v)
	}
	for i, v := range second[1:] {
		if v.Limit != measuredLimit || v.Notice != cutNoticeNone || v.Now != 4 || !v.Better {
			t.Errorf("second batch, stream %d: %+v, want it better off without lowering the bound again", i+1, v)
		}
	}
	if got := l.sources["epo-bdds"]; got.max != 4 || got.limit != measuredLimit {
		t.Errorf("source state = max %d, limit %v; want 4 and %v", got.max, got.limit, measuredLimit)
	}

	// Four streams at 7 MB/s in total finish a 2 GB file in 19 minutes; one
	// that is still cut at the limit lowers the bound once more.
	third := cutStreams(l, clock, "epo-bdds", 4, measuredLimit)
	if v := third[0]; v.Notice != cutNoticeReduced || v.Before != 4 || v.Now != 2 || !v.Better {
		t.Errorf("cut under the bound of 4: %+v, want the bound halved to 2", v)
	}
}

func TestStreamLimitNeedsEqualCutsInARow(t *testing.T) {
	// Six unrelated failures of a source over seven hours.
	l, clock := limiterAt(8, morning)
	for _, c := range []struct{ at, after time.Duration }{
		{0, 61 * time.Second}, {10 * time.Minute, 65 * time.Second},
		{time.Hour, 9 * time.Minute}, {3 * time.Hour, 9*time.Minute + 40*time.Second},
		{5 * time.Hour, 24 * time.Minute}, {7 * time.Hour, 63 * time.Second},
	} {
		*clock = morning.Add(c.at)
		// Two downloads run each time, so a limit would lower the bound.
		if v := cutStreams(l, clock, "uspto", 2, c.after); v[0] != (cutVerdict{}) || v[1] != (cutVerdict{}) {
			t.Errorf("failure after %v: %+v, want nothing made of it", c.after, v)
		}
	}
	if s := l.sources["uspto"]; s.max != 8 || s.limit != 0 {
		t.Errorf("bound = %d, limit = %v after unrelated failures; want 8 and none", s.max, s.limit)
	}

	cases := []struct {
		name   string
		after  []time.Duration
		limit  time.Duration
		reason string
	}{
		{"four equal cuts", []time.Duration{30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}, 30 * time.Minute, "four cuts in a row after the same time are a limit"},
		{"within two percent", []time.Duration{30 * time.Minute, 30*time.Minute + 30*time.Second, 30 * time.Minute, 30*time.Minute + 20*time.Second}, 30 * time.Minute, "half a minute on 30 minutes is the same time"},
		{"three equal cuts", []time.Duration{30 * time.Minute, 30 * time.Minute, 30 * time.Minute}, 0, "three cuts are not enough"},
		{"a minute apart", []time.Duration{30 * time.Minute, 31 * time.Minute, 30 * time.Minute, 31 * time.Minute}, 0, "a minute on 30 minutes is not the same time"},
		{"interrupted run", []time.Duration{30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 12 * time.Minute, 30 * time.Minute}, 0, "a cut after another time starts the count anew"},
		{"short streams", []time.Duration{299 * time.Second, 299 * time.Second, 299 * time.Second, 299 * time.Second}, 0, "streams under five minutes are ordinary failures"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, clock := limiterAt(8, morning)
			for _, after := range c.after {
				cutStreams(l, clock, "uspto", 1, after)
			}
			if got := l.sources["uspto"].limit; got != c.limit {
				t.Errorf("limit = %v, want %v: %s", got, c.limit, c.reason)
			}
		})
	}
}

func TestStreamLimitIsKeptAndRecovers(t *testing.T) {
	l, clock := limiterAt(measuredStreams, morning)
	cutStreams(l, clock, "epo-bdds", measuredStreams, measuredLimit)
	cutStreams(l, clock, "epo-bdds", measuredStreams, measuredLimit)

	// Failures after other durations, however regular, neither replace the
	// limit nor earn anything.
	for range 5 {
		if v := cutStreams(l, clock, "epo-bdds", 4, 12*time.Minute); v[0] != (cutVerdict{}) {
			t.Fatalf("cut after 12 minutes: %+v, want nothing made of it", v[0])
		}
	}
	if s := l.sources["epo-bdds"]; s.max != 4 || s.limit != measuredLimit {
		t.Fatalf("state = max %d, limit %v; want 4 and %v kept", s.max, s.limit, measuredLimit)
	}

	// Just short of six limits without a cut at the limit: nothing changes.
	quiet := l.sources["epo-bdds"].quietSince
	*clock = quiet.Add(6*measuredLimit - time.Second)
	l.full()
	if got := l.sources["epo-bdds"].max; got != 4 {
		t.Errorf("bound = %d before the quiet time is over, want 4", got)
	}
	// After it the bound doubles, and the limit is still known.
	*clock = quiet.Add(6 * measuredLimit)
	l.full()
	if s := l.sources["epo-bdds"]; s.max != 8 || s.limit != measuredLimit {
		t.Errorf("state = max %d, limit %v; want the bound back at 8 with the limit kept", s.max, s.limit)
	}
	// One cut at the known limit is enough to lower it again.
	if v := cutStreams(l, clock, "epo-bdds", measuredStreams, measuredLimit)[0]; v.Notice != cutNoticeReduced || v.Now != 4 {
		t.Errorf("cut after the bound was raised: %+v, want it lowered to 4 at once", v)
	}
	// Two quiet times later the bound is back and the limit forgotten.
	for range 2 {
		*clock = clock.Add(6 * measuredLimit)
		l.full()
	}
	if s := l.sources["epo-bdds"]; s.max != 8 || s.limit != 0 {
		t.Errorf("state = max %d, limit %v; want 8 and the limit forgotten", s.max, s.limit)
	}
}

func TestStreamLimitLeavesBoundWhenFileRunsAlone(t *testing.T) {
	// One file of a source is cut at the same time again and again while
	// nothing else of that source runs: fewer parallel downloads cannot help
	// it, so the bound stays and nothing is earned.
	l, clock := limiterAt(measuredStreams, morning)
	var notices []string
	for range 6 {
		v := cutStreams(l, clock, "uspto", 1, measuredLimit)[0]
		if v.Better {
			t.Errorf("cut of the only download: %+v, want it to count", v)
		}
		notices = append(notices, v.Notice)
	}
	if s := l.sources["uspto"]; s.max != 8 || s.limit != measuredLimit {
		t.Errorf("state = max %d, limit %v; want the bound left at 8 and the limit known", s.max, s.limit)
	}
	want := []string{"", "", "", cutNoticeAlone, "", ""}
	for i := range want {
		if notices[i] != want[i] {
			t.Errorf("notices = %q, want one notice when the limit is found: %q", notices, want)
			break
		}
	}

	// Three downloads next to each other under a bound of 8: the bound drops
	// to half of what ran, not to half of what was allowed.
	if v := cutStreams(l, clock, "uspto", 3, measuredLimit)[0]; v.Now != 1 || !v.Better {
		t.Errorf("cut with three downloads running: %+v, want the bound at 1", v)
	}
}

// cuttingAdapter stands in for a source as measured: its streams share one
// bandwidth and each is reset after the same time, so a file finishes only
// while at most fit streams run. No clock is involved: the streams run in
// rounds, and those of a round are all held until as many run as the round
// has (rounds[i], the last value for every later round), then end together.
type cuttingAdapter struct {
	mockAdapter
	fit    int
	rounds []int
	calls  atomic.Int32

	mu      sync.Mutex
	round   int
	waiting int
	gate    chan struct{}
}

func (a *cuttingAdapter) DownloadFile(ctx context.Context, _ sources.FileInfo, w io.Writer, _ sources.ProgressFunc) error {
	a.calls.Add(1)
	if _, err := io.WriteString(w, "P"); err != nil {
		return err
	}
	a.mu.Lock()
	if a.gate == nil {
		a.gate = make(chan struct{})
	}
	peers, gate := a.rounds[min(a.round, len(a.rounds)-1)], a.gate
	if a.waiting++; a.waiting == peers {
		close(gate)
		a.gate, a.waiting = nil, 0
		a.round++
	}
	a.mu.Unlock()
	select {
	case <-gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if peers > a.fit {
		return errStreamReset
	}
	_, err := io.WriteString(w, "K")
	return err
}

// scaledLimits takes the clock out of the limiter: streams of any length
// count, any two durations are the same, and no quiet time passes. Tests that use it prove that the
// queue acts on the limiter's verdicts; when a time limit is found is
// decided, and tested, with the real thresholds above.
func scaledLimits(t *testing.T) {
	t.Helper()
	minLimit, tolerance, quiet := minStreamLimit, cutTolerance, recoverAfter
	// A limit of some microseconds is not forgotten within the test.
	minStreamLimit, cutTolerance, recoverAfter = time.Nanosecond, 1, 1<<30
	t.Cleanup(func() { minStreamLimit, cutTolerance, recoverAfter = minLimit, tolerance, quiet })
}

func seedFiles(t *testing.T, db *database.DB, n int) []string {
	t.Helper()
	return seedQueueFiles(t, db, &scriptedAdapter{}, n)
}

func TestQueueLowersConcurrencyWhenStreamsAreCut(t *testing.T) {
	fastQueue(t)
	scaledLimits(t)
	db, registry, hooksManager, cfg := setupTestEnv(t)
	// Two attempts only: the files finish because the cuts that lower the
	// bound do not use them up.
	cfg.MaxConcurrent, cfg.MaxAttempts = 4, 2
	a := &cuttingAdapter{fit: 2, rounds: []int{4, 4, 2}}
	registry.Register(a)
	ids := seedFiles(t, db, 4)
	d := New(db, registry, hooksManager, cfg)
	var counted, uncounted atomic.Int32
	d.OnAttempt = func(r AttemptResult) {
		switch {
		case r.Cut == nil:
		case r.Uncounted:
			uncounted.Add(1)
		default:
			counted.Add(1)
		}
	}
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if jobs := jobsByState(t, db); len(jobs) != 0 {
		t.Fatalf("jobs left: %+v, want every file downloaded", jobs)
	}
	// Four streams are cut, four again (the limit is found, the bound drops
	// to two), then the files finish two at a time.
	if counted.Load() != 4 || uncounted.Load() != 4 || a.calls.Load() != 12 {
		t.Errorf("counted cuts = %d, uncounted = %d, streams = %d; want 4, 4 and 12", counted.Load(), uncounted.Load(), a.calls.Load())
	}
	limits := d.SourceLimits()
	if len(limits) != 1 || limits[0].SourceID != "mock" || limits[0].MaxConcurrent != 2 {
		t.Errorf("source limits = %+v, want mock at 2 downloads at a time", limits)
	}
}

func TestQueueCountsCutsOfFileThatRunsAlone(t *testing.T) {
	fastQueue(t)
	scaledLimits(t)
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxConcurrent, cfg.MaxAttempts = 4, 5
	a := &cuttingAdapter{rounds: []int{1}}
	registry.Register(a)
	ids := seedFiles(t, db, 1)
	d := New(db, registry, hooksManager, cfg)
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	// Every cut counts, also those after the limit was found at the fourth:
	// five streams, and the source keeps its four downloads at a time.
	job := jobsByState(t, db)[ids[0]]
	if job.State != database.JobFailed || job.Attempts != 5 || job.UncountedAttempts != 0 || job.StreamCuts != 5 || job.CutBytes != 1 {
		t.Errorf("job = %+v, want failed after 5 counted attempts, each cut at 1 byte", job)
	}
	if a.calls.Load() != 5 {
		t.Errorf("streams = %d, want 5", a.calls.Load())
	}
	if limits := d.SourceLimits(); len(limits) != 1 || limits[0].MaxConcurrent != 4 {
		t.Errorf("source limits = %+v, want the limit known and the bound left at 4", limits)
	}
	if counts, err := d.QueueCounts(); err != nil || counts.Failed != 1 || counts.RetryingAfterCut != 0 {
		t.Errorf("queue counts = %+v, %v; want one failed job", counts, err)
	}
}

// slotAdapter records how many downloads ran at the same time.
type slotAdapter struct {
	mockAdapter
	running, peak atomic.Int32
}

func (a *slotAdapter) DownloadFile(ctx context.Context, _ sources.FileInfo, w io.Writer, _ sources.ProgressFunc) error {
	n := a.running.Add(1)
	defer a.running.Add(-1)
	for {
		peak := a.peak.Load()
		if n <= peak || a.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	sleepCtx(ctx, 2*time.Millisecond)
	_, err := io.WriteString(w, "PK")
	return err
}

func TestQueueKeepsToBoundOfSource(t *testing.T) {
	fastQueue(t)
	pollInterval = time.Millisecond
	db, registry, hooksManager, cfg := setupTestEnv(t)
	cfg.MaxConcurrent = 8
	a := &slotAdapter{}
	registry.Register(a)
	ids := seedFiles(t, db, 60)
	d := New(db, registry, hooksManager, cfg)
	// The source was found to cut its streams and is down to one download
	// at a time, while eight workers look for jobs.
	d.limits.state("mock").max = 1
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if jobs := jobsByState(t, db); len(jobs) != 0 {
		t.Fatalf("jobs left: %d, want every file downloaded", len(jobs))
	}
	if got := a.peak.Load(); got != 1 {
		t.Errorf("downloads at the same time = %d, want 1", got)
	}
}

// deadlineAdapter writes a byte and then sends nothing more, like a stream
// that only the loader's download timeout ends.
type deadlineAdapter struct{ mockAdapter }

func (*deadlineAdapter) DownloadFile(ctx context.Context, _ sources.FileInfo, w io.Writer, _ sources.ProgressFunc) error {
	if _, err := io.WriteString(w, "P"); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestDownloadTimeoutIsNotALimitOfTheSource(t *testing.T) {
	fastQueue(t)
	scaledLimits(t)
	db, registry, hooksManager, cfg := setupTestEnv(t)
	// Two files at a time, each attempt ended by the loader's own timeout
	// after one second: four ends after the same duration.
	cfg.MaxConcurrent, cfg.MaxAttempts, cfg.DownloadTimeout = 2, 2, 1
	registry.Register(&deadlineAdapter{})
	ids := seedFiles(t, db, 2)
	d := New(db, registry, hooksManager, cfg)
	var cuts atomic.Int32
	d.OnAttempt = func(r AttemptResult) {
		if r.Cut != nil {
			cuts.Add(1)
		}
	}
	if _, err := d.Enqueue(ids, "cli"); err != nil {
		t.Fatal(err)
	}
	runBatch(t, d, "worker", ids)

	if limits := d.SourceLimits(); len(limits) != 0 || d.limits.state("mock").max != 2 {
		t.Errorf("source limits = %+v, bound = %d; want the loader's timeout not taken for a limit of the source", limits, d.limits.state("mock").max)
	}
	for _, job := range jobsByState(t, db) {
		if job.State != database.JobFailed || job.Attempts != 2 || job.StreamCuts != 0 || job.CutBytes != 0 ||
			!strings.Contains(job.LastError, "BULK_LOADER_DOWNLOAD_TIMEOUT") {
			t.Errorf("job = %+v, want failed after 2 attempts that name the download timeout and are no stream cuts", job)
		}
	}
	if cuts.Load() != 0 {
		t.Errorf("attempts reported as stream cuts = %d, want 0", cuts.Load())
	}
}

func TestDownloadThatOnlyWaitsIsNoStreamNextToOthers(t *testing.T) {
	// One file of a source is cut at the limit again and again. Each time,
	// a job of the same source is claimed whose file another process still
	// holds: it takes a slot for an instant and transfers nothing.
	l, clock := limiterAt(measuredStreams, morning)
	for range 6 {
		begin := *clock
		st := l.start("uspto")
		l.transfers("uspto", st)
		waiting := l.start("uspto")
		l.done("uspto", waiting)
		*clock = begin.Add(measuredLimit + time.Second)
		if v := l.cut("uspto", st, begin, begin.Add(measuredLimit)); v.Better || v.Notice == cutNoticeReduced {
			t.Fatalf("cut of the only transfer: %+v, want it to count and the bound left alone", v)
		}
		l.done("uspto", st)
	}
	if got := l.sources["uspto"].max; got != measuredStreams {
		t.Errorf("bound = %d, want %d: no other download transferred", got, measuredStreams)
	}
}
