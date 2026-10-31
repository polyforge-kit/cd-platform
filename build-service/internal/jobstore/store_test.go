package jobstore

import (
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
	if _, err := store.Get(job.JobID); err == nil || !strings.Contains(err.Error(), "decode job record") {
		t.Fatalf("Get(corrupt) error = %v", err)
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
