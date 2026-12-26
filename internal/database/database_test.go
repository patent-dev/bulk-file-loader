package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/patent-dev/bulk-file-loader/config"
	"github.com/patent-dev/bulk-file-loader/internal/database/dbtest"
)

func setupTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := New(dbtest.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestSettings(t *testing.T) {
	db := setupTestDB(t)

	// Test SetSetting and GetSetting
	if err := db.SetSetting("test_key", "test_value"); err != nil {
		t.Fatal(err)
	}

	value, err := db.GetSetting("test_key")
	if err != nil {
		t.Fatal(err)
	}
	if value != "test_value" {
		t.Errorf("GetSetting() = %q, want test_value", value)
	}

	// Test HasSetting
	if !db.HasSetting("test_key") {
		t.Error("HasSetting() = false, want true")
	}
	if db.HasSetting("nonexistent_key") {
		t.Error("HasSetting(nonexistent) = true, want false")
	}

	// Test GetSetting for nonexistent key
	_, err = db.GetSetting("nonexistent_key")
	if err == nil {
		t.Error("GetSetting(nonexistent) should return error")
	}

	// An empty key must not match another setting
	if v, err := db.GetSetting(""); err == nil {
		t.Errorf("GetSetting(\"\") = %q, want not found", v)
	}
	if db.HasSetting("") {
		t.Error("HasSetting(\"\") = true, want false")
	}
}

func TestSettingUpdate(t *testing.T) {
	db := setupTestDB(t)

	if err := db.SetSetting("key", "value1"); err != nil {
		t.Fatal(err)
	}

	if err := db.SetSetting("key", "value2"); err != nil {
		t.Fatal(err)
	}

	value, err := db.GetSetting("key")
	if err != nil {
		t.Fatal(err)
	}
	if value != "value2" {
		t.Errorf("GetSetting() = %q, want value2", value)
	}
}

func TestSourceCRUD(t *testing.T) {
	db := setupTestDB(t)

	source := &Source{
		ID:      "test-source",
		Name:    "Test Source",
		Enabled: true,
	}
	if err := db.Create(source).Error; err != nil {
		t.Fatal(err)
	}

	// Read back
	var retrieved Source
	if err := db.First(&retrieved, "id = ?", "test-source").Error; err != nil {
		t.Fatal(err)
	}
	if retrieved.Name != "Test Source" {
		t.Errorf("Name = %q, want Test Source", retrieved.Name)
	}
	if !retrieved.Enabled {
		t.Error("Enabled = false, want true")
	}

	// Update
	db.Model(&retrieved).Update("enabled", false)
	db.First(&retrieved, "id = ?", "test-source")
	if retrieved.Enabled {
		t.Error("Enabled = true after update, want false")
	}

	// Delete
	db.Delete(&Source{}, "id = ?", "test-source")
	var count int64
	db.Model(&Source{}).Where("id = ?", "test-source").Count(&count)
	if count != 0 {
		t.Errorf("Source count after delete = %d, want 0", count)
	}
}

func TestProductWithDeliveries(t *testing.T) {
	db := setupTestDB(t)

	source := &Source{ID: "s1", Name: "Source 1"}
	db.Create(source)

	product := &Product{
		ID:           "p1",
		SourceID:     "s1",
		Name:         "Product 1",
		AutoDownload: true,
	}
	db.Create(product)

	delivery := &Delivery{
		ID:        "d1",
		ProductID: "p1",
		Name:      "Delivery 1",
	}
	db.Create(delivery)

	// Test preload
	var loadedProduct Product
	if err := db.Preload("Deliveries").First(&loadedProduct, "id = ?", "p1").Error; err != nil {
		t.Fatal(err)
	}
	if len(loadedProduct.Deliveries) != 1 {
		t.Errorf("Deliveries count = %d, want 1", len(loadedProduct.Deliveries))
	}
	if loadedProduct.Deliveries[0].Name != "Delivery 1" {
		t.Errorf("Delivery name = %q, want Delivery 1", loadedProduct.Deliveries[0].Name)
	}
}

func TestFileWithDownloadEntries(t *testing.T) {
	db := setupTestDB(t)

	source := &Source{ID: "s1", Name: "Source 1"}
	db.Create(source)

	product := &Product{ID: "p1", SourceID: "s1", Name: "Product 1"}
	db.Create(product)

	delivery := &Delivery{ID: "d1", ProductID: "p1", Name: "Delivery 1"}
	db.Create(delivery)

	file := &File{
		ID:         "f1",
		DeliveryID: "d1",
		ProductID:  "p1",
		SourceID:   "s1",
		FileName:   "test.zip",
		FileSize:   1024,
	}
	db.Create(file)

	entry := &DownloadEntry{
		FileID: "f1",
		Status: DownloadStatusPending,
	}
	db.Create(entry)

	// Test preload
	var loadedFile File
	if err := db.Preload("DownloadEntries").First(&loadedFile, "id = ?", "f1").Error; err != nil {
		t.Fatal(err)
	}
	if len(loadedFile.DownloadEntries) != 1 {
		t.Errorf("DownloadEntries count = %d, want 1", len(loadedFile.DownloadEntries))
	}
	if loadedFile.DownloadEntries[0].Status != DownloadStatusPending {
		t.Errorf("Entry status = %q, want pending", loadedFile.DownloadEntries[0].Status)
	}
}

func TestSQLiteWALMode(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		DBDriver: "sqlite",
		DataDir:  dir,
	}

	db, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var journalMode string
	db.Raw("PRAGMA journal_mode").Scan(&journalMode)
	if journalMode != "wal" {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var busyTimeout int
	db.Raw("PRAGMA busy_timeout").Scan(&busyTimeout)
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}

	// Verify the database file was created
	dbPath := filepath.Join(dir, "bulk-loader.db")
	reopened, err := New(&config.Config{DBDriver: "sqlite", DataDir: dir})
	if err != nil {
		t.Fatalf("failed to reopen database at %s: %v", dbPath, err)
	}
	_ = reopened.Close()
}

func TestWebhookCRUD(t *testing.T) {
	db := setupTestDB(t)

	webhook := &Webhook{
		Name:    "Test Webhook",
		URL:     "https://example.com/hook",
		Events:  `["download.completed"]`,
		Enabled: true,
	}
	if err := db.Create(webhook).Error; err != nil {
		t.Fatal(err)
	}

	if webhook.ID == 0 {
		t.Error("Webhook ID should be auto-generated")
	}

	var retrieved Webhook
	db.First(&retrieved, webhook.ID)
	if retrieved.Name != "Test Webhook" {
		t.Errorf("Name = %q, want Test Webhook", retrieved.Name)
	}
	if retrieved.URL != "https://example.com/hook" {
		t.Errorf("URL = %q, want https://example.com/hook", retrieved.URL)
	}
}

func TestStartupCleanupSparesDownloadsOfLiveProcesses(t *testing.T) {
	cfg := dbtest.Config(t)
	db, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Create(&Source{ID: "s1", Name: "Source 1"}).Error)
	must(db.Create(&Product{ID: "p1", SourceID: "s1", Name: "Product 1"}).Error)
	must(db.Create(&Delivery{ID: "d1", ProductID: "p1", Name: "Delivery 1"}).Error)
	now := time.Now().UTC()
	held, expired := now.Add(time.Minute), now.Add(-time.Minute)
	for _, f := range []struct {
		id    string
		lease *time.Time
	}{{"live", &held}, {"dead", &expired}, {"orphan", nil}} {
		must(db.Create(&File{ID: f.id, DeliveryID: "d1", ProductID: "p1", SourceID: "s1", FileName: f.id + ".zip"}).Error)
		must(db.Create(&DownloadEntry{FileID: f.id, Status: DownloadStatusDownloading}).Error)
		if f.lease != nil {
			must(db.Create(&DownloadJob{FileID: f.id, State: JobRunning, ClaimedBy: "other:1",
				LeaseUntil: f.lease, NextAttemptAt: now}).Error)
		}
	}

	// A second process starting up (the CLI next to a running server).
	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	want := map[string]string{"live": DownloadStatusDownloading, "dead": DownloadStatusFailed, "orphan": DownloadStatusFailed}
	for id, status := range want {
		var entry DownloadEntry
		must(reopened.Where("file_id = ?", id).First(&entry).Error)
		if entry.Status != status {
			t.Errorf("%s: status = %q, want %q", id, entry.Status, status)
		}
	}
}

// TestMigrationOfQueueBeforeStreamCuts opens a database whose download
// tables are those of version 0.4.1, with a job and a download entry in
// them: the columns added since must read as zero, not as NULL.
func TestMigrationOfQueueBeforeStreamCuts(t *testing.T) {
	cfg := dbtest.Config(t)
	db, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"stream_cuts", "cut_bytes", "cut_seconds", "uncounted_attempts"} {
		if err := db.Migrator().DropColumn(&DownloadJob{}, column); err != nil {
			t.Fatalf("drop download_jobs.%s: %v", column, err)
		}
	}
	for _, column := range []string{"resumed_from", "stream_resumes"} {
		if err := db.Migrator().DropColumn(&DownloadEntry{}, column); err != nil {
			t.Fatalf("drop download_entries.%s: %v", column, err)
		}
	}
	db.Create(&Source{ID: "epo-bdds", Name: "EPO BDDS"})
	db.Create(&Product{ID: "prod", SourceID: "epo-bdds", Name: "Product"})
	db.Create(&Delivery{ID: "del", ProductID: "prod", Name: "Delivery"})
	if err := db.Create(&File{ID: "file-1", DeliveryID: "del", ProductID: "prod", SourceID: "epo-bdds", FileName: "file.zip"}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.Exec("INSERT INTO download_jobs (file_id, state, attempts, max_attempts, next_attempt_at, requested_by, version, created_at, updated_at) VALUES (?, ?, 3, 5, ?, 'cli', 4, ?, ?)",
		"file-1", JobRetrying, now, now, now).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO download_entries (file_id, status, progress, created_at) VALUES (?, ?, 1600000000, ?)",
		"file-1", DownloadStatusFailed, now).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var job DownloadJob
	if err := db.First(&job, "file_id = ?", "file-1").Error; err != nil {
		t.Fatalf("read the old job: %v", err)
	}
	if job.Attempts != 3 || job.StreamCuts != 0 || job.CutBytes != 0 || job.CutSeconds != 0 || job.UncountedAttempts != 0 {
		t.Errorf("old job = %+v, want its 3 attempts and zero in the new columns", job)
	}
	var zero int64
	if err := db.Model(&DownloadJob{}).Where("cut_bytes = 0 AND stream_cuts = 0 AND uncounted_attempts = 0").Count(&zero).Error; err != nil || zero != 1 {
		t.Errorf("jobs with zero in the new columns = %d, %v; want 1 (not NULL)", zero, err)
	}
	var entry DownloadEntry
	if err := db.First(&entry, "file_id = ?", "file-1").Error; err != nil || entry.ResumedFrom != 0 || entry.StreamResumes != 0 {
		t.Errorf("old entry = %+v, %v; want zero in the new columns", entry, err)
	}
}
