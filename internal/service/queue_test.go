package service

import (
	"context"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/internal/database"
)

func syncedCPC(t *testing.T) (*Service, string, []string) {
	t.Helper()
	svc := setupTestService(t)
	productID := seedCatalogueProduct(t, svc, cpcCatalogue())
	res, err := svc.SyncProduct(context.Background(), productID)
	if err != nil {
		t.Fatal(err)
	}
	return svc, productID, res.NewFileIDs
}

func TestFileStatusFollowsDownloadJob(t *testing.T) {
	svc, _, ids := syncedCPC(t)
	now := time.Now()
	next := now.Add(4 * time.Minute)
	for _, j := range []database.DownloadJob{
		{FileID: ids[0], State: database.JobQueued, MaxAttempts: 5, NextAttemptAt: now},
		{FileID: ids[1], State: database.JobRetrying, Attempts: 2, MaxAttempts: 5, NextAttemptAt: next, LastError: "connection reset"},
		{FileID: ids[2], State: database.JobFailed, Attempts: 5, MaxAttempts: 5, NextAttemptAt: now, LastError: "not found (404)"},
	} {
		if err := svc.DB.Create(&j).Error; err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]string{ids[0]: "queued", ids[1]: "retrying", ids[2]: "failed"}
	for id, status := range want {
		f, err := svc.GetFile(id)
		if err != nil {
			t.Fatal(err)
		}
		if string(f.Status) != status {
			t.Errorf("%s status = %s, want %s", id, f.Status, status)
		}
	}
	retrying, _ := svc.GetFile(ids[1])
	if deref(retrying.Attempts) != 2 || retrying.NextAttemptAt == nil || deref(retrying.ErrorMessage) != "connection reset" {
		t.Errorf("retrying file = attempts %v next %v error %v", retrying.Attempts, retrying.NextAttemptAt, retrying.ErrorMessage)
	}
	if retrying.StreamCuts != nil || retrying.CutAfterBytes != nil {
		t.Errorf("retrying file = cuts %v at %v, want none after an ordinary failure", retrying.StreamCuts, retrying.CutAfterBytes)
	}
	if res, err := svc.ListFilesFiltered(FileFilter{Status: "queued"}, 0, 0); err != nil || res.Total != 1 {
		t.Errorf("queued filter = %d, %v; want 1", res.Total, err)
	}
}

// TestStreamCutsAreReported uses the state of a full EPO BDDS download
// measured on 2026-12-26: files reset after 30 minutes at about 1.6 GB, on
// their third attempt of five.
func TestStreamCutsAreReported(t *testing.T) {
	svc, _, ids := syncedCPC(t)
	now := time.Now()
	for _, j := range []database.DownloadJob{
		{FileID: ids[0], State: database.JobRetrying, Attempts: 3, MaxAttempts: 5, NextAttemptAt: now.Add(4 * time.Minute),
			LastError:  "Download failed: stream error: stream ID 5; INTERNAL_ERROR; received from peer",
			StreamCuts: 3, CutBytes: 1_600_000_000, CutSeconds: 1800},
		{FileID: ids[1], State: database.JobRetrying, Attempts: 1, MaxAttempts: 5, NextAttemptAt: now.Add(time.Minute), LastError: "connection reset"},
	} {
		if err := svc.DB.Create(&j).Error; err != nil {
			t.Fatal(err)
		}
	}

	cut, err := svc.GetFile(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if cut.Status != "retrying" || deref(cut.StreamCuts) != 3 || deref(cut.CutAfterBytes) != 1_600_000_000 || deref(cut.CutAfterSeconds) != 1800 {
		t.Errorf("file = %s, cuts %v, cut after %v bytes and %v s; want retrying after 3 cuts at 1.6 GB and 1800 s",
			cut.Status, cut.StreamCuts, cut.CutAfterBytes, cut.CutAfterSeconds)
	}
	queue := svc.HealthCheck(context.Background()).Queue
	if queue == nil || queue.Retrying != 2 || deref(queue.RetryingAfterCut) != 1 {
		t.Errorf("queue = %+v, want 2 retrying of which 1 after a stream cut", queue)
	}

	// Once the next attempt runs, the last cut is no longer what the file
	// is waiting on: only the count stays.
	lease := now.Add(time.Minute)
	svc.DB.Model(&database.DownloadJob{}).Where("file_id = ?", ids[0]).
		Updates(map[string]any{"state": database.JobRunning, "lease_until": lease, "uncounted_attempts": 2})
	running, err := svc.GetFile(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if running.Status != "downloading" || running.CutAfterBytes != nil || running.CutAfterSeconds != nil ||
		deref(running.StreamCuts) != 3 || deref(running.UncountedAttempts) != 2 {
		t.Errorf("running file = %s, cut after %v bytes, %v cuts, %v uncounted; want downloading without a last cut, 3 cuts, 2 uncounted",
			running.Status, running.CutAfterBytes, running.StreamCuts, running.UncountedAttempts)
	}
}

func TestQueueRequestsAndRemovals(t *testing.T) {
	svc, _, ids := syncedCPC(t)
	jobState := func(id string) string {
		var j database.DownloadJob
		if svc.DB.Where("file_id = ?", id).Limit(1).Find(&j).RowsAffected == 0 {
			return "none"
		}
		return j.State
	}

	for _, id := range ids {
		if err := svc.DownloadFile(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.CancelDownload(ids[0]); err != nil || jobState(ids[0]) != "none" {
		t.Errorf("cancel: err %v, job %s; want the job removed", err, jobState(ids[0]))
	}
	if err := svc.SkipFile(ids[1]); err != nil || jobState(ids[1]) != "none" {
		t.Errorf("skip: err %v, job %s; want the job removed", err, jobState(ids[1]))
	}
	if err := svc.CancelDownload(ids[0]); err == nil {
		t.Error("cancelling a file that is not queued must report not found")
	}

	// A given-up file starts over when requested again.
	svc.DB.Model(&database.DownloadJob{}).Where("file_id = ?", ids[2]).
		Updates(map[string]any{"state": database.JobFailed, "attempts": 5})
	if err := svc.DownloadFile(ids[2]); err != nil || jobState(ids[2]) != database.JobQueued {
		t.Errorf("re-request: err %v, job %s; want queued", err, jobState(ids[2]))
	}
}

func TestScheduledSyncQueuesNewFiles(t *testing.T) {
	svc := setupTestService(t)
	productID := seedCatalogueProduct(t, svc, cpcCatalogue())
	svc.DB.Model(&database.Product{}).Where("id = ?", productID).Update("auto_download", true)

	svc.RunScheduledSync(productID)

	var jobs []database.DownloadJob
	svc.DB.Find(&jobs)
	if len(jobs) != 3 || jobs[0].RequestedBy != "schedule" {
		t.Errorf("jobs = %+v, want the 3 new files queued by the schedule", jobs)
	}
}

func TestServerHeartbeat(t *testing.T) {
	svc := setupTestService(t)
	if svc.Server() != nil {
		t.Fatal("no server has run yet")
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc.SetContext(ctx)
	svc.RunServer()
	deadline := time.Now().Add(2 * time.Second)
	for svc.Server() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	hb := svc.Server()
	if hb == nil || hb.Owner != Owner() {
		t.Fatalf("heartbeat = %+v, want this process", hb)
	}

	cancel()
	svc.Wait()
	if svc.Server() != nil {
		t.Error("the heartbeat must be removed on shutdown")
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
