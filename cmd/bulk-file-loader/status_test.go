package cli

import (
	"testing"

	"github.com/patent-dev/bulk-file-loader/api/generated"
)

// TestQueueSummaryTellsStreamCutsApart uses the queue of a full EPO BDDS
// download as seen on 2026-12-26, when 16 files kept being reset after 30
// minutes and the status line read as ordinary progress.
func TestQueueSummaryTellsStreamCutsApart(t *testing.T) {
	cut := 16
	got := queueSummary(generated.QueueCounts{Running: 8, Retrying: 16, RetryingAfterCut: &cut})
	if want := "0 queued, 8 running, 16 retrying (16 after a stream cut), 0 failed"; got != want {
		t.Errorf("queueSummary = %q, want %q", got, want)
	}
	got = queueSummary(generated.QueueCounts{Queued: 3, Running: 2, Retrying: 1})
	if want := "3 queued, 2 running, 1 retrying, 0 failed"; got != want {
		t.Errorf("queueSummary = %q, want %q", got, want)
	}
}
