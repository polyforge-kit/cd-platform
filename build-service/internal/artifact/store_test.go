package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

func TestLocalStorePutAndResolveIntegrity(t *testing.T) {
	dataDir := t.TempDir()
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(dataDir, "jobs", "job-one", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("real artifact bytes")
	candidatePath := filepath.Join(workspace, "SampleApp.zip")
	if err := os.WriteFile(candidatePath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	artifact, err := store.Put(context.Background(), "job-one", buildtarget.ArtifactCandidate{
		Path:        candidatePath,
		FileName:    "SampleApp.zip",
		ContentType: "application/zip",
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	expectedHash := sha256.Sum256(content)
	if artifact.SizeBytes != int64(len(content)) || artifact.SHA256 != hex.EncodeToString(expectedHash[:]) {
		t.Fatalf("artifact metadata = %+v", artifact)
	}
	if !filepath.IsAbs(artifact.Path) || !strings.HasPrefix(artifact.Path, filepath.Join(dataDir, "artifacts")) {
		t.Fatalf("artifact path = %q", artifact.Path)
	}
	if err := store.Resolve("job-one", artifact); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	tampered := artifact
	tampered.SHA256 = strings.Repeat("0", 64)
	if err := store.Resolve("job-one", tampered); err == nil {
		t.Fatal("Resolve accepted wrong SHA-256")
	}
	tampered = artifact
	tampered.SizeBytes++
	if err := store.Resolve("job-one", tampered); err == nil {
		t.Fatal("Resolve accepted wrong size")
	}
	tampered = artifact
	tampered.Path = filepath.Join(dataDir, "outside.zip")
	if err := store.Resolve("job-one", tampered); err == nil {
		t.Fatal("Resolve accepted path outside artifact store")
	}
}

func TestLocalStoreRejectsCandidateOutsideWorkspace(t *testing.T) {
	dataDir := t.TempDir()
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.zip")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = store.Put(context.Background(), "job-one", buildtarget.ArtifactCandidate{
		Path:     outside,
		FileName: "outside.zip",
	})
	if err == nil || !strings.Contains(err.Error(), "resolve workspace") {
		t.Fatalf("Put error = %v", err)
	}

	workspace := filepath.Join(dataDir, "jobs", "job-one", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = store.Put(context.Background(), "job-one", buildtarget.ArtifactCandidate{
		Path:     outside,
		FileName: "outside.zip",
	})
	if err == nil || !strings.Contains(err.Error(), "outside workspace") {
		t.Fatalf("Put error = %v", err)
	}
}

func TestLocalStoreHonorsCanceledContext(t *testing.T) {
	dataDir := t.TempDir()
	store, err := NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(dataDir, "jobs", "job-one", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	candidatePath := filepath.Join(workspace, "artifact.zip")
	if err := os.WriteFile(candidatePath, []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Put(ctx, "job-one", buildtarget.ArtifactCandidate{
		Path:     candidatePath,
		FileName: "artifact.zip",
	}); err == nil {
		t.Fatal("Put succeeded with canceled context")
	}
}
