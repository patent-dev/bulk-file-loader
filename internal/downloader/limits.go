package downloader

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Stream limit detection for sources that cannot continue a download; see
// docs/download-queue.md. Variables so tests can change them.
var (
	// minStreamLimit is the shortest duration taken for a time limit of the
	// source; streams that break earlier are ordinary failures.
	minStreamLimit = 5 * time.Minute
	// cutTolerance is how far two stream durations may differ, as a fraction
	// of the longer one, to count as the same time limit.
	cutTolerance = 0.02
	// limitCuts is the number of cuts in a row, all after the same duration,
	// that make a time limit.
	limitCuts = 4
	// recoverAfter is the quiet time, in multiples of the limit, after which
	// a lowered bound is doubled again and, back at the maximum, the limit
	// is forgotten.
	recoverAfter time.Duration = 6
)

// runHistory bounds the cuts remembered while a limit is being looked for.
const runHistory = 32

// streamCut is one download stream that received data and then broke.
type streamCut struct {
	start, end time.Time
}

func (c streamCut) elapsed() time.Duration { return c.end.Sub(c.start) }

// sameDuration reports whether two streams were cut after the same time.
func sameDuration(a, b time.Duration) bool {
	return float64((a - b).Abs()) <= cutTolerance*float64(max(a, b))
}

// stream is one running download of a source.
type stream struct {
	// bound is the source's bound when the stream started.
	bound int
	// peak is the highest number of downloads of the source that
	// transferred at the same time as this one, itself included.
	peak int
	// live is set once the download transfers; one that only waits for its
	// file is no stream next to the others.
	live bool
}

// sourceState is what this process knows about one source's downloads.
type sourceState struct {
	streams map[*stream]struct{}
	max     int           // downloads allowed at a time
	limit   time.Duration // time limit of one stream, 0 while unknown
	// run holds the latest cuts in a row that came after the same duration,
	// while no limit is known.
	run []streamCut
	// quietSince is when a stream was last cut at the limit or the bound
	// last changed.
	quietSince  time.Time
	aloneWarned bool
}

// sourceLimits bounds the parallel downloads per source. Every source starts
// at the configured maximum. The bound of a source is lowered when its
// streams are cut by a time limit while they share the source with other
// downloads, and raised again after a quiet time.
type sourceLimits struct {
	mu            sync.Mutex
	maxConcurrent int
	sources       map[string]*sourceState
	now           func() time.Time
}

func newSourceLimits(maxConcurrent int) *sourceLimits {
	return &sourceLimits{maxConcurrent: maxConcurrent, sources: map[string]*sourceState{}, now: time.Now}
}

func (l *sourceLimits) state(source string) *sourceState {
	s, ok := l.sources[source]
	if !ok {
		s = &sourceState{max: l.maxConcurrent, streams: map[*stream]struct{}{}}
		l.sources[source] = s
	}
	return s
}

// recover raises a lowered bound, one doubling per quiet time, and forgets
// the limit once the bound has been back at the maximum for a quiet time: a
// limit that still holds is found again from the cuts that follow.
func (l *sourceLimits) recover(source string, s *sourceState) {
	if s.limit == 0 || l.now().Sub(s.quietSince) < recoverAfter*s.limit {
		return
	}
	s.quietSince = l.now()
	if s.max < l.maxConcurrent {
		before := s.max
		s.max = min(s.max*2, l.maxConcurrent)
		slog.Info("No download stream of this source was cut for a while; running more downloads at a time again",
			"source", source, "streamLimit", s.limit.Round(time.Second).String(), "maxConcurrentBefore", before, "maxConcurrentNow", s.max)
		return
	}
	slog.Info("No download stream of this source was cut for a while; its stream time limit is forgotten",
		"source", source, "streamLimit", s.limit.Round(time.Second).String())
	s.limit, s.run, s.aloneWarned = 0, nil, false
}

// full lists the sources that run as many downloads as they are allowed.
func (l *sourceLimits) full() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for id, s := range l.sources {
		l.recover(id, s)
		if len(s.streams) >= s.max {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// start registers a download of the source: it takes one of the source's
// slots.
func (l *sourceLimits) start(source string) *stream {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.state(source)
	st := &stream{bound: s.max}
	s.streams[st] = struct{}{}
	return st
}

// transfers notes that the download st of the source began to transfer.
func (l *sourceLimits) transfers(source string, st *stream) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st.live = true
	live := 0
	for other := range l.state(source).streams {
		if other.live {
			live++
		}
	}
	for other := range l.state(source).streams {
		if other.live {
			other.peak = max(other.peak, live)
		}
	}
}

func (l *sourceLimits) done(source string, st *stream) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.state(source).streams, st)
}

// What a cut made the limiter do, for the log.
const (
	cutNoticeNone    = ""
	cutNoticeReduced = "reduced" // fewer downloads at a time from now on
	cutNoticeAlone   = "alone"   // cut at the limit although no other download ran
)

// cutVerdict is the limiter's reading of one cut.
type cutVerdict struct {
	// Limit is the source's stream time limit when this cut came at it, 0
	// otherwise.
	Limit time.Duration
	// Better means the next attempt of the file runs with fewer downloads
	// next to it than this one had.
	Better bool
	// Notice is set when the cut is worth one log line; Before and Now are
	// the source's bound around it.
	Notice      string
	Before, Now int
}

// separate reports whether two of the cuts came from streams that did not
// run at the same time: a single event, such as a network outage, cannot
// have ended both.
func separate(cuts []streamCut) bool {
	for i, a := range cuts {
		for _, b := range cuts[i+1:] {
			if !a.end.After(b.start) || !b.end.After(a.start) {
				return true
			}
		}
	}
	return false
}

// cut records that the stream st of the source received data from begin to
// end and then broke.
//
// A time limit is taken from limitCuts cuts in a row that all came after the
// same duration (within cutTolerance, at least minStreamLimit), two of them
// from streams that did not overlap. A cut after any other duration starts
// the count anew. A known limit is not replaced by another one; it is
// forgotten after a quiet time (see recover).
//
// A cut at the limit lowers the source's bound when the stream shared the
// source with other downloads: to half of what ran next to it. It does so
// once per bound: cuts of other streams that started under the old bound do
// not lower it again. A stream that ran alone changes nothing.
func (l *sourceLimits) cut(source string, st *stream, begin, end time.Time) cutVerdict {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.state(source)
	this := streamCut{start: begin, end: end}
	elapsed := this.elapsed()

	if s.limit == 0 {
		if elapsed < minStreamLimit {
			s.run = nil
			return cutVerdict{}
		}
		if len(s.run) > 0 && !sameDuration(s.run[0].elapsed(), elapsed) {
			s.run = nil
		}
		s.run = append(s.run, this)
		if len(s.run) > runHistory {
			s.run = s.run[1:]
		}
		if len(s.run) < limitCuts || !separate(s.run) {
			return cutVerdict{}
		}
		s.limit = elapsed
		for _, c := range s.run {
			s.limit = min(s.limit, c.elapsed())
		}
		s.run = nil
	} else if !sameDuration(elapsed, s.limit) {
		return cutVerdict{}
	}

	s.quietSince = l.now()
	v := cutVerdict{Limit: s.limit, Before: s.max, Now: s.max}
	switch {
	case st.peak > 1 && st.bound == s.max && s.max > 1:
		s.max = max(min(s.max, st.peak)/2, 1)
		v.Now, v.Better, v.Notice = s.max, true, cutNoticeReduced
	case st.peak > s.max:
		// Started before the bound was lowered.
		v.Better = true
	case st.peak <= 1 && !s.aloneWarned:
		s.aloneWarned = true
		v.Notice = cutNoticeAlone
	}
	return v
}

// SourceLimit is a source whose download streams are cut after a fixed time.
type SourceLimit struct {
	SourceID string `json:"sourceId"`
	// StreamLimitSeconds is the time after which the source cuts a download
	// stream, as found from repeated cuts.
	StreamLimitSeconds int `json:"streamLimitSeconds"`
	// MaxConcurrent is how many downloads of the source run at a time now.
	MaxConcurrent int `json:"maxConcurrent"`
}

// SourceLimits lists the sources for which this process found a stream time
// limit.
func (d *Downloader) SourceLimits() []SourceLimit {
	l := d.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []SourceLimit
	for id, s := range l.sources {
		if s.limit > 0 {
			out = append(out, SourceLimit{SourceID: id, StreamLimitSeconds: int(s.limit.Seconds()), MaxConcurrent: s.max})
		}
	}
	slices.SortFunc(out, func(a, b SourceLimit) int { return strings.Compare(a.SourceID, b.SourceID) })
	return out
}
