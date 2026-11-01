package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

func TestLocalStorePutAndResolve(t *testing.T) {
	dataDir, jobID, workspace := artifactTestLayout(t)
	candidate := filepath.Join(workspace, "output", "Sample-1.0.0-macos.zip")
	if err := os.MkdirAll(filepath.Dir(candidate), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("zip bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	published, err := store.Put(context.Background(), jobID, publishtarget.ArtifactCandidate{
		Path:        candidate,
		FileName:    "Sample-1.0.0-macos.zip",
		ContentType: "application/zip",
	})
	if err != nil {
		t.Fatal(err)
	}
	if published.Name != "Sample-1.0.0-macos.zip" ||
		published.SizeBytes != int64(len("zip bytes")) ||
		published.SHA256 == "" ||
		published.ContentType != "application/zip" {
		t.Fatalf("published artifact = %+v", published)
	}
	if err := store.Resolve(jobID, published); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(published.Path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Resolve(jobID, published); err == nil {
		t.Fatal("tampered artifact was accepted")
	}
}

func TestLocalStoreRejectsEscapesAndInvalidCandidates(t *testing.T) {
	dataDir, jobID, workspace := artifactTestLayout(t)
	outside := filepath.Join(t.TempDir(), "outside.zip")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cases := []publishtarget.ArtifactCandidate{
		{Path: outside, FileName: "outside.zip"},
		{Path: filepath.Join(workspace, "missing.zip"), FileName: "missing.zip"},
		{Path: outside, FileName: "../escape.zip"},
	}
	for _, candidate := range cases {
		if _, err := store.Put(context.Background(), jobID, candidate); err == nil {
			t.Fatalf("invalid candidate was accepted: %+v", candidate)
		}
	}

	inside := filepath.Join(workspace, "link.zip")
	if err := os.Symlink(outside, inside); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), jobID, publishtarget.ArtifactCandidate{
		Path:     inside,
		FileName: "link.zip",
	}); err == nil {
		t.Fatal("escaping symlink candidate was accepted")
	}
}

func TestLocalStoreHonorsCanceledContext(t *testing.T) {
	dataDir, jobID, workspace := artifactTestLayout(t)
	candidate := filepath.Join(workspace, "output.zip")
	if err := os.WriteFile(candidate, []byte(strings.Repeat("x", 1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Put(ctx, jobID, publishtarget.ArtifactCandidate{
		Path:     candidate,
		FileName: "output.zip",
	}); err == nil {
		t.Fatal("canceled store operation succeeded")
	}
}

func artifactTestLayout(t *testing.T) (string, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	jobID := "publish-artifact-test"
	workspace := filepath.Join(dataDir, "jobs", jobID, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	return dataDir, jobID, workspace
}
