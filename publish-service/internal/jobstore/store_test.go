package jobstore

import (
	"encoding/json"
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
	store.now = func() time.Time { return now.Add(30 * time.Second) }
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
	if !got.UpdatedAt.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("UpdatedAt = %v", got.UpdatedAt)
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
	if len(list.Items) != 2 {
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
	secondCorruptDir := filepath.Join(store.Root(), "publish-aaa-corrupt")
	if err := os.MkdirAll(secondCorruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondCorruptDir, "job.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(job.JobID); err == nil {
		t.Fatal("corrupt job record was accepted")
	}
	healthy := testJob("publish-healthy", publishtarget.StateFailed, time.Now().Add(time.Minute))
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
	if len(snapshot.Issues) != 2 || snapshot.Issues[0].JobID != "publish-aaa-corrupt" || snapshot.Issues[1].JobID != job.JobID {
		t.Fatalf("issues = %+v", snapshot.Issues)
	}
	if _, err := store.InterruptRunning(time.Now()); err == nil {
		t.Fatal("InterruptRunning accepted a corrupt record")
	}
}

func TestStoreIdempotentSaveLegacyFallbackAndEvidenceRefs(t *testing.T) {
	dataDir := t.TempDir()
	store, err := New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 8, 2, 0, 0, 0, time.UTC)
	savedAt := created.Add(time.Minute)
	store.now = func() time.Time { return savedAt }
	job := testJob("publish-evidence", publishtarget.StateSucceeded, created)
	job.Stage = publishtarget.StageFinished
	job.ReleaseVersion = "2.0.0"
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	job.ReleaseVersion = "2.0.1"
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return savedAt.Add(time.Minute) }
	if err := store.Save(job); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Get(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.UpdatedAt.Equal(savedAt) {
		t.Fatalf("idempotent Save refreshed UpdatedAt to %v", loaded.UpdatedAt)
	}

	jobDir, err := store.JobDir(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(jobDir, "workspace", "input")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(workspace, "source.zip")
	if err := os.WriteFile(sourcePath, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactDir := filepath.Join(dataDir, "artifacts", job.JobID)
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	publishedPath := filepath.Join(artifactDir, "published.zip")
	if err := os.WriteFile(publishedPath, []byte("published"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := loaded
	legacy.UpdatedAt = time.Time{}
	legacy.StartedAt = &savedAt
	legacy.SourceArtifact = &publishtarget.SourceArtifact{Path: sourcePath}
	legacy.PublishedArtifact = &publishtarget.PublishedArtifact{Path: publishedPath}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "job.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	logPath, err := store.LogPath(job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}

	snapshot, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || !snapshot.Items[0].Job.UpdatedAt.Equal(savedAt) {
		t.Fatalf("legacy item = %+v", snapshot.Items)
	}
	refs := snapshot.Items[0].EvidenceRefs
	if len(refs) != 4 || refs[0].Kind != "job_record" || refs[1].Kind != "log" || refs[2].Kind != "artifact" || refs[3].Kind != "artifact" {
		t.Fatalf("evidence refs = %+v", refs)
	}
	outsidePath := filepath.Join(dataDir, "outside.zip")
	if err := os.WriteFile(outsidePath, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy.SourceArtifact = &publishtarget.SourceArtifact{Path: outsidePath}
	legacy.UpdatedAt = snapshot.Items[0].Job.UpdatedAt
	if err := store.Save(legacy); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.List()
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Items[0].EvidenceRefs; len(got) != 3 {
		t.Fatalf("escaping source evidence was included: %+v", got)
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
