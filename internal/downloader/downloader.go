package downloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/patent-dev/bulk-file-loader/config"
	"github.com/patent-dev/bulk-file-loader/internal/database"
	"github.com/patent-dev/bulk-file-loader/internal/hooks"
	"github.com/patent-dev/bulk-file-loader/internal/sources"
)

var (
	ErrDownloadInProgress = errors.New("download already in progress")
	// ErrDownloadStopping is Cancel's answer for a download that is being
	// ended for another reason and is not cancelled by the call.
	ErrDownloadStopping = errors.New("download is already being stopped, not cancelled")
	ErrFileNotFound     = errors.New("file not found")
	ErrSourceNotFound   = errors.New("source not found")
)

type activeDownload struct {
	cancel    func() bool
	productID string
}

type Downloader struct {
	db       *database.DB
	registry *sources.Registry
	hooks    *hooks.Manager
	cfg      *config.Config

	semaphore chan struct{}
	progress  *ProgressTracker
	active    sync.Map // fileID -> *activeDownload

	// limits bounds the parallel downloads per source; claimMu makes
	// claiming a job and taking its source's slot one step.
	limits  *sourceLimits
	claimMu sync.Mutex
	// claimed holds the files whose jobs this process's workers run. All
	// of them claim under one owner name, so the name does not tell a
	// worker that a job with an expired lease is still run by another one.
	claimed sync.Map // fileID -> struct{}
	// waits holds the files whose attempts are put off because the file is
	// being downloaded elsewhere.
	waits sync.Map // fileID -> *busyWait

	// OnAttempt, when set, is called after every attempt this process's
	// queue workers make.
	OnAttempt func(AttemptResult)
}

func New(db *database.DB, registry *sources.Registry, hooks *hooks.Manager, cfg *config.Config) *Downloader {
	return &Downloader{
		db:        db,
		registry:  registry,
		hooks:     hooks,
		cfg:       cfg,
		semaphore: make(chan struct{}, cfg.MaxConcurrent),
		progress:  NewProgressTracker(),
		limits:    newSourceLimits(cfg.MaxConcurrent),
	}
}

// Uncounted attempts; see docs/download-queue.md. Variables so tests can
// change them.
var (
	// progressFraction is the part of a file, as a divisor, that an attempt
	// must add to the partial file to not count against the file's attempts.
	progressFraction int64 = 20
	// progressMin is the least such progress, and the progress asked of a
	// file of unknown size.
	progressMin int64 = 1 << 20
)

// checkpointBytes is how far a transfer may run ahead of its resume record.
// A variable so tests can change it.
var checkpointBytes int64 = 16 << 20

// maxUncountedAttempts bounds the attempts of one request that do not count.
const maxUncountedAttempts = 20

// attempt describes one download attempt for the queue.
type attempt struct {
	// started and ended bound the transfer itself, without the wait for a
	// slot and without reading a partial file again; deadline is when the
	// download timeout ends it.
	started, ended, deadline time.Time
	// received is the number of bytes this attempt wrote; size is how much
	// of the file was stored when it ended.
	received, size int64
	// broke tells that the transfer itself failed; timedOut that it was
	// ended by the loader's own download timeout.
	broke, timedOut bool
	// resumable tells that the source can continue a partial file;
	// resumedFrom is the size of the one this attempt started with.
	resumable   bool
	resumedFrom int64
	// partial is the size of the partial file kept for the next attempt to
	// continue, 0 when nothing was kept.
	partial int64
	// total is the size of the file as far as known, 0 otherwise.
	total int64
	// began, when set, is called when the transfer begins.
	began func()
	// cancelled tells that the user cancelled the download, whatever else
	// ended it at the same time.
	cancelled bool
}

// progressed reports whether the attempt left the partial file so much
// larger than it found it that the attempt does not count.
func (a attempt) progressed() bool {
	return a.partial > 0 && a.partial-a.resumedFrom >= max(a.total/progressFraction, progressMin)
}

// Download downloads the file and reports the outcome in its download entry.
func (d *Downloader) Download(ctx context.Context, fileID string) error {
	_, err := d.download(ctx, fileID, nil, nil)
	return err
}

// download makes one attempt. owns, when set, reports whether this worker
// still holds the file's job; a worker that lost it leaves the partial file
// alone.
func (d *Downloader) download(ctx context.Context, fileID string, owns func() bool, began func()) (attempt, error) {
	att := attempt{began: began}
	// The cancel function exists before the download is registered, so a
	// Cancel at any point finds one.
	// Only a cancel through it is the user's: any other end of the context
	// (shutdown, a signal to the command, a lost job) is an interruption
	// that keeps what can be continued.
	ctx, cancelCause := context.WithCancelCause(ctx)
	defer cancelCause(nil)
	cancel := func() bool {
		cancelCause(errCancelRequested)
		return errors.Is(context.Cause(ctx), errCancelRequested)
	}
	if _, loaded := d.active.LoadOrStore(fileID, &activeDownload{cancel: cancel}); loaded {
		return att, ErrDownloadInProgress
	}
	defer d.active.Delete(fileID)

	var file database.File
	if err := d.db.Preload("Delivery.Product").First(&file, "id = ?", fileID).Error; err != nil {
		return att, ErrFileNotFound
	}
	att.total = file.FileSize

	adapter, ok := d.registry.Get(file.SourceID)
	if !ok {
		return att, ErrSourceNotFound
	}
	d.active.Store(fileID, &activeDownload{cancel: cancel, productID: file.ProductID})
	resumable, canResume := adapter.(sources.ResumableAdapter)
	att.resumable = canResume

	// Acquire semaphore
	select {
	case d.semaphore <- struct{}{}:
		defer func() { <-d.semaphore }()
	case <-ctx.Done():
		att.cancelled = errors.Is(context.Cause(ctx), errCancelRequested)
		return att, ctx.Err()
	}

	// Open the temp file. A source that can resume continues the partial
	// file an earlier attempt left; every other source starts from zero.
	downloadPath := d.getDownloadPath(&file)
	tempPath := downloadPath + partialSuffix
	mkdirErr := os.MkdirAll(filepath.Dir(downloadPath), 0755)
	var part *partial
	var openErr error
	if mkdirErr == nil {
		part, openErr = openPartial(tempPath, canResume)
		if errors.Is(openErr, errPartialBusy) {
			// Another process still writes the file, whatever the queue
			// says: this is not an attempt.
			return att, fmt.Errorf("%w: %w", ErrDownloadInProgress, openErr)
		}
	}

	// Create download entry
	now := time.Now()
	entry := &database.DownloadEntry{
		FileID:    fileID,
		Status:    database.DownloadStatusDownloading,
		StartedAt: &now,
	}
	if err := d.db.Create(entry).Error; err != nil {
		if part != nil {
			part.close()
		}
		return att, fmt.Errorf("failed to create download entry: %w", err)
	}
	d.progress.IncrementStatusVersion()

	// Emit download started event
	d.emitEvent(hooks.EventDownloadStarted, &file, nil)
	slog.Info("Download started", "fileID", fileID, "file", file.FileName, "listedBytes", file.FileSize)

	if mkdirErr != nil {
		return att, d.handleError(entry, &file, "FILESYSTEM_ERROR", "Failed to create directory", mkdirErr)
	}
	if openErr != nil {
		return att, d.handleError(entry, &file, "FILESYSTEM_ERROR", "Failed to create temp file", openErr)
	}
	defer part.close()
	att.resumedFrom = part.from.Offset
	entry.ResumedFrom = part.from.Offset

	// Track progress
	d.progress.Start(fileID, file.FileName, file.FileSize)
	defer d.progress.Complete(fileID)

	// The checksum covers the whole file; count the bytes actually received,
	// which is the only reliable size for sources that do not list one.
	hasher := sha256.New()
	counter := &byteCounter{}
	writer := io.MultiWriter(part.f, hasher, counter)

	// Download file
	fileInfo := sources.FileInfo{
		ExternalID:        file.ExternalID,
		FileName:          file.FileName,
		FileSize:          file.FileSize,
		Checksum:          file.ExpectedChecksum,
		ChecksumAlgorithm: file.ChecksumAlgorithm,
		DownloadURI:       file.DownloadURI,
	}

	var entryMu sync.Mutex
	var lastDBUpdate time.Time
	lastLog := now
	progress := func(bytesWritten, totalBytes int64) {
		d.progress.Update(fileID, bytesWritten, totalBytes)

		// Throttle database updates to reduce SQLite write contention
		entryMu.Lock()
		att.total = max(att.total, totalBytes)
		if time.Since(lastDBUpdate) >= 5*time.Second {
			entry.Progress = bytesWritten
			entry.TotalBytes = totalBytes
			d.db.Save(entry)
			lastDBUpdate = time.Now()
		}
		// One log line per file at most every 30 seconds keeps long
		// transfers visible in the server log without flooding it.
		if time.Since(lastLog) >= progressLogInterval {
			slog.Info("Download progress", "fileID", fileID, "bytes", bytesWritten, "totalBytes", totalBytes)
			lastLog = time.Now()
		}
		entryMu.Unlock()
	}

	var err error
	var res sources.ResumeResult
	switch {
	case !canResume:
		err = d.transfer(ctx, &att, func(ctx context.Context) error {
			return adapter.DownloadFile(ctx, fileInfo, writer, progress)
		})
	default:
		if part.from.Offset > 0 {
			d.progress.Resume(fileID, part.from.Offset)
			slog.Info("Continuing partial download", "fileID", fileID, "fromBytes", part.from.Offset)
			// Reading the stored bytes again is not part of the transfer
			// and its timeout.
			if err = part.rehash(ctx, hasher); err != nil {
				if ctx.Err() == nil {
					// The stored bytes cannot be read: nothing to continue.
					part.from = sources.ResumePoint{}
				}
				res.Next = part.from
				break
			}
		}
		// The record of what can be continued follows the transfer, so a
		// process that is killed loses at most checkpointBytes. saved is
		// the offset on record, or the one a record could not be written
		// for: the next one is tried checkpointBytes later either way.
		saved := part.from.Offset
		warned := false
		checkpoint := func(at sources.ResumePoint) {
			// Called after the bytes reached the file. Anything that does
			// not describe the file as it is now is not recorded.
			if at.Validator == "" || at.Offset <= 0 || at.Offset != part.from.Offset+counter.n {
				return
			}
			if saved > 0 && at.Offset-saved < checkpointBytes {
				return
			}
			saved = at.Offset
			if err := part.keep(at); err != nil && !warned {
				// Once per attempt.
				warned = true
				slog.Warn("Resume record not written, a killed download continues from an earlier one", "fileID", fileID,
					"atBytes", at.Offset, "error", err)
			}
		}
		// A restart within the attempt makes a second transfer of it.
		resumes := 0
		download := func(ctx context.Context) error {
			var err error
			res, err = resumable.DownloadFileFrom(ctx, fileInfo, part.from, writer, progress, checkpoint)
			return err
		}
		err = d.transfer(ctx, &att, download)
		if errors.Is(err, sources.ErrResumeRejected) && part.from.Offset+counter.n > 0 {
			// The source does not serve the rest of what is stored:
			// download the whole file in this attempt.
			slog.Warn("Partial download cannot be continued, starting from zero", "fileID", fileID,
				"discardedBytes", part.from.Offset+counter.n, "error", err)
			if err = part.restart(); err == nil {
				resumes = res.Resumes
				hasher.Reset()
				counter.n = 0
				saved = 0
				entry.ResumedFrom = 0
				// What this attempt stores from here on is all progress on
				// the file the source has now.
				att.resumedFrom = 0
				d.progress.Resume(fileID, 0)
				err = d.transfer(ctx, &att, download)
			}
		}
		if errors.Is(err, sources.ErrResumeRejected) {
			res.Next = sources.ResumePoint{}
		}
		res.Resumes += resumes
	}
	att.received = counter.n
	size := part.from.Offset + counter.n
	att.size = size

	if err != nil {
		att.broke = !att.started.IsZero()
		userCancelled := errors.Is(context.Cause(ctx), errCancelRequested)
		switch {
		case owns != nil && !owns():
			// Another worker holds the job by now: the partial file and
			// its record are no longer this worker's to change. If the job
			// is gone altogether, nothing will continue the file.
			part.close()
			d.removePartials([]string{fileID})
		case canResume && !userCancelled && res.Next.Offset > 0 && res.Next.Offset == size &&
			res.Next.Validator != "" && part.keep(res.Next) == nil:
			// What is stored stays for the next attempt to continue. Bytes
			// without a validator cannot be continued and are not kept.
			att.partial = size
		default:
			part.discard()
		}
		part.close()
		entry.Progress = size
		if userCancelled {
			att.cancelled = true
			return att, d.handleCancelled(entry, &file)
		}
		if ctx.Err() != nil {
			// Interrupted by a shutdown, a signal to the command or by
			// losing the job to another worker, not by the user: the job
			// stays queued, so no download.cancelled event.
			cause := context.Cause(ctx)
			entry.Status = database.DownloadStatusCancelled
			entry.ErrorMessage = "interrupted by shutdown"
			if errors.Is(cause, errLeaseLost) {
				entry.ErrorMessage = errLeaseLost.Error()
			}
			d.db.Save(entry)
			d.progress.IncrementStatusVersion()
			return att, cause
		}
		if att.timedOut {
			err = fmt.Errorf("stopped by the download timeout (BULK_LOADER_DOWNLOAD_TIMEOUT) after %s at %d bytes: %w",
				att.ended.Sub(att.started).Round(time.Second), size, err)
		}
		return att, d.handleError(entry, &file, "DOWNLOAD_ERROR", "Download failed", err)
	}

	// Move temp file to final location
	if err := part.complete(downloadPath, size); err != nil {
		removePartial(tempPath)
		return att, d.handleError(entry, &file, "FILESYSTEM_ERROR", "Failed to move file", err)
	}

	localChecksum := "sha256:" + hex.EncodeToString(hasher.Sum(nil))

	var checksumAlerts []hooks.Alert
	if file.ExpectedChecksum != "" && localChecksum != file.ExpectedChecksum {
		slog.Warn("Checksum mismatch", "fileID", fileID, "expected", file.ExpectedChecksum, "got", localChecksum)
		checksumAlerts = append(checksumAlerts, hooks.Alert{
			Type:     "checksum_mismatch",
			Message:  fmt.Sprintf("expected %s, got %s", file.ExpectedChecksum, localChecksum),
			Severity: "warning",
		})
		d.emitEvent(hooks.EventChecksumMismatch, &file, checksumAlerts)
	}
	completedAt := time.Now()
	entry.Progress = size
	entry.TotalBytes = size
	entry.Status = database.DownloadStatusCompleted
	entry.LocalPath = downloadPath
	entry.LocalChecksum = localChecksum
	entry.CompletedAt = &completedAt
	entry.StreamResumes = res.Resumes
	if err := d.db.Save(entry).Error; err != nil {
		slog.Error("Failed to update download entry", "error", err)
	}
	d.progress.IncrementStatusVersion()

	d.emitCompletedEvent(&file, size, downloadPath, localChecksum, nil)

	// streamResumes is how often the source cut the stream and the download
	// was continued within this attempt; resumedFromBytes is what earlier
	// attempts had stored.
	elapsed := time.Since(now)
	slog.Info("Download completed", "fileID", fileID, "path", downloadPath,
		"bytes", size, "duration", elapsed.Round(time.Millisecond).String(),
		"bytesPerSecond", int64(float64(counter.n)/max(elapsed.Seconds(), 0.001)),
		"streamResumes", res.Resumes, "resumedFromBytes", entry.ResumedFrom)
	return att, nil
}

// transfer runs one transfer under the download timeout and notes in att
// when it ran and whether the timeout ended it. The timeout holds for the
// attempt: a second transfer of the same attempt gets what the first left.
func (d *Downloader) transfer(ctx context.Context, att *attempt, run func(context.Context) error) error {
	// The timeout covers the transfer, not the wait for a slot.
	if att.started.IsZero() {
		if att.began != nil {
			att.began()
		}
		att.started = time.Now()
		att.deadline = att.started.Add(time.Duration(d.cfg.DownloadTimeout) * time.Second)
	}
	tctx, cancel := context.WithDeadline(ctx, att.deadline)
	defer cancel()
	err := run(tctx)
	att.ended = time.Now()
	att.timedOut = err != nil && ctx.Err() == nil && tctx.Err() == context.DeadlineExceeded
	return err
}

func (d *Downloader) Cancel(fileID string) error {
	if val, ok := d.active.Load(fileID); ok {
		if !val.(*activeDownload).cancel() {
			// A shutdown or the loss of its job ends the download already
			// and keeps what it stored: the cancel came too late for it.
			return ErrDownloadStopping
		}
		return nil
	}
	return ErrFileNotFound
}

func (d *Downloader) ActiveDownloads() []DownloadProgress {
	return d.progress.GetAll()
}

func (d *Downloader) MaxConcurrent() int {
	return cap(d.semaphore)
}

func (d *Downloader) IsActive(fileID string) bool {
	_, ok := d.active.Load(fileID)
	return ok
}

func (d *Downloader) GetProgress(fileID string) *DownloadProgress {
	return d.progress.Get(fileID)
}

func (d *Downloader) StatusVersion() uint64 {
	return d.progress.StatusVersion()
}

func (d *Downloader) getDownloadPath(file *database.File) string {
	// Structure: {data_dir}/downloads/{source}/{product}/{filename}
	return filepath.Join(
		d.cfg.DownloadsPath(),
		file.SourceID,
		file.ProductID,
		file.FileName,
	)
}

func (d *Downloader) handleError(entry *database.DownloadEntry, file *database.File, code, message string, err error) error {
	entry.Status = database.DownloadStatusFailed
	entry.ErrorMessage = fmt.Sprintf("%s: %v", message, err)
	d.db.Save(entry)
	d.progress.IncrementStatusVersion()

	event := hooks.NewEvent(hooks.EventDownloadFailed, file.SourceID).
		WithFile(file.ID, file.FileName, file.FileSize, "", "").
		WithError(code, entry.ErrorMessage)
	d.hooks.Emit(context.Background(), event)

	return fmt.Errorf("%s: %w", message, err)
}

func (d *Downloader) handleCancelled(entry *database.DownloadEntry, file *database.File) error {
	entry.Status = database.DownloadStatusCancelled
	d.db.Save(entry)
	d.progress.IncrementStatusVersion()

	event := hooks.NewEvent(hooks.EventDownloadCancelled, file.SourceID).
		WithFile(file.ID, file.FileName, file.FileSize, "", "")
	d.hooks.Emit(context.Background(), event)

	return context.Canceled
}

func (d *Downloader) emitEvent(eventType string, file *database.File, alerts []hooks.Alert) {
	event := hooks.NewEvent(eventType, file.SourceID).
		WithFile(file.ID, file.FileName, file.FileSize, "", "")

	for _, alert := range alerts {
		event.WithAlert(alert.Type, alert.Message, alert.Severity)
	}

	d.hooks.Emit(context.Background(), event)
}

func (d *Downloader) emitCompletedEvent(file *database.File, size int64, path, checksum string, alerts []hooks.Alert) {
	event := hooks.NewEvent(hooks.EventDownloadCompleted, file.SourceID).
		WithFile(file.ID, file.FileName, size, checksum, path)

	for _, alert := range alerts {
		event.WithAlert(alert.Type, alert.Message, alert.Severity)
	}

	d.hooks.Emit(context.Background(), event)
}

// progressLogInterval is the minimum gap between progress log lines of one
// download.
const progressLogInterval = 30 * time.Second

// byteCounter counts the bytes written through it.
type byteCounter struct{ n int64 }

func (c *byteCounter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
