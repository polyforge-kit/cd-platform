package jobstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

func TestStoreCreateSaveAndGet(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	savedAt := created.Add(time.Minute)
	store.now = func() time.Time { return savedAt }
	job := testJob("job-abc", buildtarget.StateRunning, created)
	if err := store.Create(job); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.Create(job); err == nil {
		t.Fatal("Create(duplicate) succeeded")
	}

	job.TargetID = "target-updated"
	job.Stage = buildtarget.StageFetching
	if err := store.Save(job); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := store.Get(job.JobID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if loaded.TargetID != "target-updated" || loaded.Stage != buildtarget.StageFetching {
		t.Fatalf("loaded job = %+v", loaded)
	}
	if !loaded.UpdatedAt.Equal(savedAt) {
		t.Fatalf("UpdatedAt = %v, want %v", loaded.UpdatedAt, savedAt)
	}
	store.now = func() time.Time { return savedAt.Add(time.Minute) }
	if err := store.Save(job); err != nil {
		t.Fatalf("idempotent Save: %v", err)
	}
	unchanged, err := store.Get(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.UpdatedAt.Equal(savedAt) {
		t.Fatalf("idempotent Save refreshed UpdatedAt to %v", unchanged.UpdatedAt)
	}

	dir := filepath.Join(store.Root(), job.JobID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temporary job file was not removed: %s", entry.Name())
		}
	}
	if _, err := store.Get("job-missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get(missing) error = %v, want os.ErrNotExist", err)
	}
}

func TestStoreInterruptRunningOnRestart(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	for _, job := range []buildtarget.Job{
		testJob("job-running", buildtarget.StateRunning, created),
		testJob("job-succeeded", buildtarget.StateSucceeded, created.Add(time.Minute)),
	} {
		if err := store.Create(job); err != nil {
			t.Fatal(err)
		}
	}

	restartAt := created.Add(5 * time.Minute)
	interrupted, err := store.InterruptRunning(restartAt)
	if err != nil {
		t.Fatalf("InterruptRunning: %v", err)
	}
	if len(interrupted) != 1 || interrupted[0] != "job-running" {
		t.Fatalf("interrupted = %v", interrupted)
	}

	running, err := store.Get("job-running")
	if err != nil {
		t.Fatal(err)
	}
	if running.State != buildtarget.StateInterrupted || running.Stage != buildtarget.StageFinished {
		t.Fatalf("running job after restart = %+v", running)
	}
	if running.FinishedAt == nil || !running.FinishedAt.Equal(restartAt) {
		t.Fatalf("FinishedAt = %v, want %v", running.FinishedAt, restartAt)
	}
	if !running.UpdatedAt.Equal(restartAt) {
		t.Fatalf("UpdatedAt = %v, want %v", running.UpdatedAt, restartAt)
	}
	if running.Error == nil || running.Error.Code != "interrupted" {
		t.Fatalf("interrupt error = %+v", running.Error)
	}

	succeeded, err := store.Get("job-succeeded")
	if err != nil {
		t.Fatal(err)
	}
	if succeeded.State != buildtarget.StateSucceeded {
		t.Fatalf("terminal succeeded job changed to %q", succeeded.State)
	}
}

func TestStoreRejectsInvalidIDsAndCorruption(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../escape", "job-ok/../../escape", "other"} {
		if err := store.Create(testJob(id, buildtarget.StateRunning, time.Now())); err == nil {
			t.Errorf("Create(%q) succeeded", id)
		}
	}

	job := testJob("job-corrupt", buildtarget.StateRunning, time.Now())
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	path, err := store.JobDir(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "job.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	secondCorruptDir := filepath.Join(store.Root(), "job-aaa-corrupt")
	if err := os.MkdirAll(secondCorruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondCorruptDir, "job.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(job.JobID); err == nil || !strings.Contains(err.Error(), "decode job record") {
		t.Fatalf("Get(corrupt) error = %v", err)
	}
	healthy := testJob("job-healthy", buildtarget.StateFailed, time.Now().Add(time.Minute))
	if err := store.Create(healthy); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].Job.JobID != healthy.JobID {
		t.Fatalf("healthy items = %+v", snapshot.Items)
	}
	if len(snapshot.Issues) != 2 || snapshot.Issues[0].JobID != "job-aaa-corrupt" || snapshot.Issues[1].JobID != job.JobID {
		t.Fatalf("issues = %+v", snapshot.Issues)
	}
	if _, err := store.InterruptRunning(time.Now()); err == nil {
		t.Fatal("InterruptRunning accepted a corrupt record")
	}
}

func TestStoreLegacyUpdatedAtFallbackAndEvidenceRefs(t *testing.T) {
	dataDir := t.TempDir()
	store, err := New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	started := created.Add(time.Minute)
	job := testJob("job-evidence", buildtarget.StateSucceeded, created)
	job.StartedAt = &started
	job.Stage = buildtarget.StageFinished
	artifactDir := filepath.Join(dataDir, "artifacts", job.JobID)
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(artifactDir, "app.zip")
	if err := os.WriteFile(artifactPath, []byte("artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	job.Artifact = &buildtarget.Artifact{Path: artifactPath}
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	logPath, err := store.LogPath(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}

	legacy := job
	legacy.UpdatedAt = time.Time{}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Root(), job.JobID, "job.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Get(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.UpdatedAt.Equal(started) {
		t.Fatalf("legacy UpdatedAt = %v, want %v", loaded.UpdatedAt, started)
	}
	snapshot, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 {
		t.Fatalf("items = %+v", snapshot.Items)
	}
	refs := snapshot.Items[0].EvidenceRefs
	if len(refs) != 3 || refs[0].Kind != "job_record" || refs[1].Kind != "log" || refs[2].Kind != "artifact" {
		t.Fatalf("evidence refs = %+v", refs)
	}
	outsidePath := filepath.Join(dataDir, "outside.zip")
	if err := os.WriteFile(outsidePath, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded.Artifact = &buildtarget.Artifact{Path: outsidePath}
	if err := store.Save(loaded); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.List()
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Items[0].EvidenceRefs; len(got) != 2 {
		t.Fatalf("escaping artifact evidence was included: %+v", got)
	}
}

func TestStoreListFailsWhenRootCannotBeScanned(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.Root()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Root(), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(); err == nil {
		t.Fatal("List succeeded with an unreadable data root")
	}
}

func testJob(jobID string, state buildtarget.State, createdAt time.Time) buildtarget.Job {
	return buildtarget.Job{
		Version:      1,
		JobID:        jobID,
		TargetID:     "macos-desktop",
		PluginID:     "test.plugin",
		RequestedRef: "main",
		State:        state,
		Stage:        buildtarget.StageFetching,
		CreatedAt:    createdAt,
	}
}
