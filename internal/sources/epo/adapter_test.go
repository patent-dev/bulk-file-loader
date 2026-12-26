package epo

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/internal/sources"
	bdds "github.com/patent-dev/epo-bdds"
)

func TestParseFileSize(t *testing.T) {
	tests := []struct {
		input string
		want  int64
	}{
		// EPO API returns lowercase "kB"
		{"450.1 kB", 460902},
		{"1.5 GB", 1610612736},
		{"16 MB", 16777216},
		{"318.5 MB", 333971456},
		// Uppercase should also work
		{"500 KB", 512000},
		{"2 TB", 2199023255552},
		// Edge cases
		{"100 B", 100},
		{"0 B", 0},
		{"", 0},
		{"invalid", 0},
	}

	for _, tt := range tests {
		got := parseFileSize(tt.input)
		if got != tt.want {
			t.Errorf("parseFileSize(%q) = %d, want %d", tt.input, got, tt.want)
		}
	}
}

func TestParsFileSizeCaseInsensitive(t *testing.T) {
	// The key fix: EPO returns "kB" not "KB", "Mb" etc.
	// All variations should work.
	kb := parseFileSize("100 kB")
	if kb == 0 {
		t.Error("parseFileSize(\"100 kB\") returned 0, lowercase kB must be recognized")
	}

	gb := parseFileSize("1.5 Gb")
	if gb == 0 {
		t.Error("parseFileSize(\"1.5 Gb\") returned 0, mixed case must be recognized")
	}
}

// The values below are those of a download from the live BDDS server on
// 2026-12-26: product 20, delivery 470, file 7850, 406624 bytes, with the
// ETag it sent.
const (
	bddsFileSize = 406624
	bddsETag     = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1756994543836756"`
	// bddsStaleETag is the non-matching value BDDS answered with the whole
	// file.
	bddsStaleETag = `"p-epo-bdds-euwe3-gcs-bddspubprod/94/2025/09/Full_Text_ES_frontfile.zip/1111111111111111"`
)

var bddsFile = sources.FileInfo{FileName: "Full_Text_ES_frontfile.zip", DownloadURI: "20/470/7850"}

func TestDownloadFileFromReportsWhereToContinue(t *testing.T) {
	// The client gave up after the stream broke at byte 150000.
	var got bdds.DownloadOptions
	a := New()
	a.download = func(_ context.Context, productID, deliveryID, fileID int, _ io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
		if productID != 20 || deliveryID != 470 || fileID != 7850 {
			t.Errorf("requested %d/%d/%d, want 20/470/7850", productID, deliveryID, fileID)
		}
		got = *opts
		opts.Progress(150000, -1)
		return nil, &bdds.DownloadInterruptedError{Offset: 150000, Size: bddsFileSize, ETag: bddsETag, Elapsed: 30 * time.Minute, Err: io.ErrUnexpectedEOF}
	}
	var total int64 = -1
	res, err := a.DownloadFileFrom(context.Background(), bddsFile, sources.ResumePoint{}, io.Discard, func(_, t int64) { total = t }, nil)
	if err == nil || errors.Is(err, sources.ErrResumeRejected) {
		t.Fatalf("err = %v, want the interruption", err)
	}
	next := sources.ResumePoint{Offset: 150000, Validator: bddsETag}
	if res.Next != next {
		t.Errorf("next = %+v, want %+v", res.Next, next)
	}
	if got.Offset != 0 || got.ETag != "" || got.Restart != nil {
		t.Errorf("options = %+v, want a download from the start that leaves a restart to the caller", got)
	}
	if total != 0 {
		t.Errorf("unknown total reported as %d, want 0", total)
	}

	// The next call continues under the ETag. BDDS reset its stream once
	// more and the client continued it within the call: two streams, of
	// which the client counts both as appended to stored bytes.
	a.download = func(_ context.Context, _, _, _ int, _ io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
		got = *opts
		opts.Stream(bdds.DownloadStream{Offset: 150000, Size: bddsFileSize, ETag: bddsETag})
		opts.Stream(bdds.DownloadStream{Offset: 300000, Size: bddsFileSize, ETag: bddsETag})
		return &bdds.DownloadResult{Size: bddsFileSize, ETag: bddsETag, Resumes: 2}, nil
	}
	res, err = a.DownloadFileFrom(context.Background(), bddsFile, next, io.Discard, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Offset != 150000 || got.ETag != bddsETag {
		t.Errorf("options = offset %d, ETag %s; want 150000 and the stored ETag", got.Offset, got.ETag)
	}
	if res.Resumes != 1 {
		t.Errorf("resumes = %d, want the one the client reported", res.Resumes)
	}
}

func TestDownloadFileFromTellsWhatTheDestinationHolds(t *testing.T) {
	from := sources.ResumePoint{Offset: 150000, Validator: bddsETag}
	cases := []struct {
		name     string
		err      error
		next     sources.ResumePoint
		rejected bool
	}{
		// The interruption names the offset and ETag to go on with, which
		// are not those the call was given.
		{"interrupted further on", &bdds.DownloadInterruptedError{Offset: 300000, Size: bddsFileSize, ETag: bddsETag, Err: io.ErrUnexpectedEOF},
			sources.ResumePoint{Offset: 300000, Validator: bddsETag}, false},
		// BDDS answered a stale If-Range with status 200 and the whole
		// file, and an offset beyond the file with status 416.
		{"whole file sent", &bdds.ResumeRejectedError{Offset: 150000, StatusCode: 200, Size: bddsFileSize, ETag: bddsETag, Reason: "the server sent the whole file instead of the requested range"},
			sources.ResumePoint{}, true},
		{"offset outside the file", &bdds.ResumeRejectedError{Offset: 150000, StatusCode: 416, Size: 100000, Reason: "the offset is not inside the file"},
			sources.ResumePoint{}, true},
		// An interruption without an ETag, or with a weak one, cannot be
		// continued under If-Range: nothing is kept.
		{"interrupted without ETag", &bdds.DownloadInterruptedError{Offset: 300000, Size: bddsFileSize, Err: io.ErrUnexpectedEOF},
			sources.ResumePoint{}, false},
		{"interrupted with weak ETag", &bdds.DownloadInterruptedError{Offset: 300000, Size: bddsFileSize, ETag: "W/" + bddsETag, Err: io.ErrUnexpectedEOF},
			sources.ResumePoint{}, false},
		// A failed write: what the file holds is unknown.
		{"write failed", &bdds.DestinationError{Err: errors.New("write failed at byte 200000: no space left on device")},
			sources.ResumePoint{}, false},
		// Any other failure left the destination as it was.
		{"no connection", errors.New("dial tcp: connection refused"), from, false},
		{"rate limited", &bdds.RateLimitError{RetryAfter: 60}, from, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := New()
			a.download = func(context.Context, int, int, int, io.Writer, *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
				return nil, c.err
			}
			res, err := a.DownloadFileFrom(context.Background(), bddsFile, from, io.Discard, nil, nil)
			if err == nil || errors.Is(err, sources.ErrResumeRejected) != c.rejected || res.Next != c.next {
				t.Errorf("next = %+v, err = %v; want next %+v, rejected %v", res.Next, err, c.next, c.rejected)
			}
		})
	}

	// The streams a call continued before it failed are counted as well.
	cut := New()
	cut.download = func(_ context.Context, _, _, _ int, _ io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
		opts.Stream(bdds.DownloadStream{Offset: 150000, Size: bddsFileSize, ETag: bddsETag})
		opts.Stream(bdds.DownloadStream{Offset: 200000, Size: bddsFileSize, ETag: bddsETag})
		opts.Stream(bdds.DownloadStream{Offset: 300000, Size: bddsFileSize, ETag: bddsETag})
		return nil, &bdds.ResumeRejectedError{Offset: 350000, StatusCode: 200, Size: bddsFileSize, ETag: bddsStaleETag, Reason: "the server sent the whole file instead of the requested range"}
	}
	if res, err := cut.DownloadFileFrom(context.Background(), bddsFile, from, io.Discard, nil, nil); !errors.Is(err, sources.ErrResumeRejected) || res.Resumes != 2 {
		t.Errorf("result = %+v, %v; want the resume rejected after 2 continued streams", res, err)
	}

	// The first response had no ETag and the one that continued it has: the
	// client announces both streams without one, and what is stored is not
	// kept under the ETag of the interruption.
	late := New()
	late.download = func(_ context.Context, _, _, _ int, _ io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
		opts.Stream(bdds.DownloadStream{Offset: 0, Size: bddsFileSize})
		opts.Stream(bdds.DownloadStream{Offset: 150000, Size: bddsFileSize})
		return nil, &bdds.DownloadInterruptedError{Offset: 300000, Size: bddsFileSize, ETag: bddsETag, Err: io.ErrUnexpectedEOF}
	}
	if res, err := late.DownloadFileFrom(context.Background(), bddsFile, sources.ResumePoint{}, io.Discard, nil, nil); err == nil || res.Next != (sources.ResumePoint{}) {
		t.Errorf("result = %+v, %v; want nothing to continue from", res, err)
	}

	// Stored bytes without an ETag are not continued: nothing would tell
	// that the file was replaced.
	a := New()
	a.download = func(context.Context, int, int, int, io.Writer, *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
		t.Error("an unguarded resume must not be requested")
		return nil, nil
	}
	res, err := a.DownloadFileFrom(context.Background(), bddsFile, sources.ResumePoint{Offset: 150000}, io.Discard, nil, nil)
	if !errors.Is(err, sources.ErrResumeRejected) || res.Next != (sources.ResumePoint{}) {
		t.Errorf("next = %+v, err = %v; want the resume rejected", res.Next, err)
	}
}

// TestClientTimeoutIsTheStallTimeout: for a download the client's timeout is
// the longest gap without data. Given the download timeout of an hour, a
// stalled stream would hang for an hour before it is continued.
func TestClientTimeoutIsTheStallTimeout(t *testing.T) {
	a := New()
	a.Configure(sources.AdapterConfig{DownloadTimeoutSeconds: 3600, StallTimeoutSeconds: 120})
	if a.stallTimeout != 120 {
		t.Errorf("client timeout = %d s, want the stall timeout of 120 s", a.stallTimeout)
	}
}

func TestDownloadReportsWhereItCanBeContinued(t *testing.T) {
	// The client announces a stream from the start under the ETag, writes
	// twice, and after a cut a second stream that writes the rest.
	script := func(etag string) downloadFunc {
		return func(_ context.Context, _, _, _ int, _ io.Writer, opts *bdds.DownloadOptions) (*bdds.DownloadResult, error) {
			opts.Stream(bdds.DownloadStream{Offset: 0, Size: bddsFileSize, ETag: etag})
			opts.Progress(32768, bddsFileSize)
			opts.Progress(150000, bddsFileSize)
			opts.Stream(bdds.DownloadStream{Offset: 150000, Size: bddsFileSize, ETag: etag})
			opts.Progress(bddsFileSize, bddsFileSize)
			return &bdds.DownloadResult{Size: bddsFileSize, ETag: etag, Resumes: 1}, nil
		}
	}
	var points []sources.ResumePoint
	record := func(at sources.ResumePoint) { points = append(points, at) }

	a := New()
	a.download = script(bddsETag)
	res, err := a.DownloadFileFrom(context.Background(), bddsFile, sources.ResumePoint{}, io.Discard, nil, record)
	if err != nil || res.Resumes != 1 {
		t.Fatalf("result = %+v, %v; want the file with one stream cut", res, err)
	}
	// Every write is a point to continue from, the first one included.
	want := []sources.ResumePoint{{Offset: 32768, Validator: bddsETag}, {Offset: 150000, Validator: bddsETag}, {Offset: bddsFileSize, Validator: bddsETag}}
	if len(points) != len(want) || points[0] != want[0] || points[1] != want[1] || points[2] != want[2] {
		t.Errorf("points = %+v, want %+v", points, want)
	}

	// The client reports a missing or weak ETag as none: nothing of such a
	// stream can be continued, so nothing is reported.
	points = nil
	a.download = script("")
	if _, err := a.DownloadFileFrom(context.Background(), bddsFile, sources.ResumePoint{}, io.Discard, nil, record); err != nil || len(points) != 0 {
		t.Errorf("points = %+v, %v; want none without a strong ETag", points, err)
	}
}
