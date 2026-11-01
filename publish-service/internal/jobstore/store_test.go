package jobstore

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

func TestStoreCreateGetListAndInterrupt(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	running := testJob("publish-running", publishtarget.StateRunning, now)
	succeeded := testJob("publish-succeeded", publishtarget.StateSucceeded, now.Add(time.Minute))
	if err := store.Create(running); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(succeeded); err != nil {
		t.Fatal(err)
	}

	recordPath := filepath.Join(store.Root(), running.JobID, "job.json")
	info, err := os.Stat(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("job record permissions = %o, want 600", got)
	}

	interrupted, err := store.InterruptRunning(now.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(interrupted) != 1 || interrupted[0] != running.JobID {
		t.Fatalf("interrupted = %v", interrupted)
	}
	got, err := store.Get(running.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != publishtarget.StateInterrupted || got.Error == nil || got.FinishedAt == nil {
		t.Fatalf("interrupted job = %+v", got)
	}
	unchanged, err := store.Get(succeeded.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.State != publishtarget.StateSucceeded {
		t.Fatalf("terminal job changed state to %s", unchanged.State)
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].JobID != running.JobID || list[1].JobID != succeeded.JobID {
		t.Fatalf("job list = %+v", list)
	}
}

func TestStoreRejectsInvalidAndCorruptRecords(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(testJob("publish-../escape", publishtarget.StateRunning, time.Now())); err == nil {
		t.Fatal("invalid job ID was accepted")
	}
	if _, err := store.Get("publish-missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing job error = %v", err)
	}

	job := testJob("publish-corrupt", publishtarget.StateRunning, time.Now())
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Root(), job.JobID, "job.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(job.JobID); err == nil {
		t.Fatal("corrupt job record was accepted")
	}
}

func TestStoreConcurrentSavesRemainReadable(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	job := testJob("publish-concurrent", publishtarget.StateRunning, time.Now())
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}

	var group sync.WaitGroup
	for i := 0; i < 32; i++ {
		group.Add(1)
		go func(value int) {
			defer group.Done()
			local := job
			local.ReleaseVersion = "1.0." + string(rune('a'+value%26))
			if err := store.Save(local); err != nil {
				t.Errorf("save: %v", err)
			}
		}(i)
	}
	group.Wait()
	if _, err := store.Get(job.JobID); err != nil {
		t.Fatalf("record is unreadable after concurrent saves: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(store.Root(), job.JobID))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".tmp" {
			t.Fatalf("temporary file remained after atomic saves: %s", entry.Name())
		}
	}
}

func testJob(id string, state publishtarget.State, created time.Time) publishtarget.Job {
	return publishtarget.Job{
		Version:        1,
		JobID:          id,
		TargetID:       "target-a",
		PluginID:       "plugin-a",
		ReleaseVersion: "1.0.0",
		State:          state,
		Stage:          publishtarget.StageVerifyingArtifact,
		CreatedAt:      created,
	}
}
