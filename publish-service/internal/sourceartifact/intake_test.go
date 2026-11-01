package sourceartifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestIntakeCopiesVerifiedSnapshot(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "app.zip")
	content := []byte("deterministic artifact")
	if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	verifier, err := New([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := verifier.Intake(context.Background(), sourcePath, digest(content), filepath.Join(t.TempDir(), "workspace"))
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Name != "app.zip" || artifact.SizeBytes != int64(len(content)) || artifact.SHA256 != digest(content) {
		t.Fatalf("artifact metadata = %+v", artifact)
	}
	got, err := os.ReadFile(artifact.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("snapshot content = %q", got)
	}
	info, err := os.Stat(artifact.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot permissions = %o", info.Mode().Perm())
	}
}

func TestIntakeRejectsOutsideSymlinkEmptyAndChecksumMismatch(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.zip")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(root, "escape.zip")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "empty.zip")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(root, "valid.zip")
	if err := os.WriteFile(valid, []byte("valid"), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier, err := New([]string{root})
	if err != nil {
		t.Fatal(err)
	}

	for name, sourcePath := range map[string]string{
		"outside symlink": escape,
		"empty":           empty,
	} {
		t.Run(name, func(t *testing.T) {
			workspace := filepath.Join(t.TempDir(), "workspace")
			if _, err := verifier.Intake(context.Background(), sourcePath, digest([]byte("x")), workspace); err == nil {
				t.Fatal("invalid source was accepted")
			}
			assertNoIntakeTemp(t, workspace)
		})
	}
	workspace := filepath.Join(t.TempDir(), "workspace")
	if _, err := verifier.Intake(context.Background(), valid, strings.Repeat("0", 64), workspace); err == nil {
		t.Fatal("checksum mismatch was accepted")
	}
	assertNoIntakeTemp(t, workspace)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := verifier.Intake(ctx, valid, digest([]byte("valid")), filepath.Join(t.TempDir(), "canceled")); err == nil {
		t.Fatal("canceled intake succeeded")
	}
}

func TestPropertyDigestMatchesContent(t *testing.T) {
	root := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		content := rapid.SliceOfN(rapid.Byte(), 1, 4096).Draw(t, "content")
		caseDir, err := os.MkdirTemp(root, "case-")
		if err != nil {
			t.Fatalf("create rapid case directory: %v", err)
		}
		sourcePath := filepath.Join(caseDir, "artifact.zip")
		if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
			t.Fatal(err)
		}
		verifier, err := New([]string{caseDir})
		if err != nil {
			t.Fatal(err)
		}
		artifact, err := verifier.Intake(context.Background(), sourcePath, digest(content), filepath.Join(caseDir, "work"))
		if err != nil {
			t.Fatal(err)
		}
		if artifact.SHA256 != digest(content) {
			t.Fatalf("digest = %s, want %s", artifact.SHA256, digest(content))
		}
	})
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func assertNoIntakeTemp(t *testing.T, workspace string) {
	t.Helper()
	inputDir := filepath.Join(workspace, "input")
	entries, err := os.ReadDir(inputDir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".intake-") {
			t.Fatalf("partial intake file remained: %s", entry.Name())
		}
	}
}
