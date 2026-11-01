package sourceartifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

type Verifier struct {
	roots []string
}

func New(roots []string) (*Verifier, error) {
	if len(roots) == 0 {
		return nil, fmt.Errorf("at least one artifact root is required")
	}
	resolved := make([]string, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			return nil, fmt.Errorf("artifact root must not be empty")
		}
		absolute, err := filepath.Abs(root)
		if err != nil {
			return nil, fmt.Errorf("resolve artifact root: %w", err)
		}
		resolved = append(resolved, filepath.Clean(absolute))
	}
	return &Verifier{roots: resolved}, nil
}

func (v *Verifier) Intake(
	ctx context.Context,
	sourcePath string,
	expectedSHA256 string,
	workspace string,
) (publishtarget.SourceArtifact, error) {
	if !filepath.IsAbs(sourcePath) {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact path must be absolute")
	}
	resolvedSource, err := filepath.EvalSymlinks(sourcePath)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("resolve source artifact: %w", err)
	}
	if !v.withinAllowedRoot(resolvedSource) {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact is outside configured roots")
	}
	info, err := os.Stat(resolvedSource)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("stat source artifact: %w", err)
	}
	if !info.Mode().IsRegular() {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact is not a regular file")
	}
	if info.Size() <= 0 {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact is empty")
	}

	workspaceAbsolute, err := filepath.Abs(workspace)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("resolve workspace: %w", err)
	}
	if err := os.MkdirAll(workspaceAbsolute, 0o700); err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("create workspace: %w", err)
	}
	inputDir := filepath.Join(workspaceAbsolute, "input")
	if err := os.MkdirAll(inputDir, 0o700); err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("create input directory: %w", err)
	}
	resolvedWorkspace, err := filepath.EvalSymlinks(workspaceAbsolute)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("resolve workspace for containment: %w", err)
	}
	resolvedInput, err := filepath.EvalSymlinks(inputDir)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("resolve input directory: %w", err)
	}
	if !pathWithin(resolvedWorkspace, resolvedInput) {
		return publishtarget.SourceArtifact{}, fmt.Errorf("input directory escapes workspace")
	}

	name := filepath.Base(resolvedSource)
	if name == "" || name == "." || name == string(filepath.Separator) {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact name is invalid")
	}
	source, err := os.Open(resolvedSource)
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("open source artifact: %w", err)
	}
	defer source.Close()

	temp, err := os.CreateTemp(resolvedInput, ".intake-*.tmp")
	if err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("create source snapshot: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return publishtarget.SourceArtifact{}, fmt.Errorf("set source snapshot permissions: %w", err)
	}

	hash := sha256.New()
	written, err := copyContext(ctx, io.MultiWriter(temp, hash), source)
	if err != nil {
		temp.Close()
		return publishtarget.SourceArtifact{}, fmt.Errorf("copy source artifact: %w", err)
	}
	if written <= 0 {
		temp.Close()
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact is empty")
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return publishtarget.SourceArtifact{}, fmt.Errorf("sync source snapshot: %w", err)
	}
	if err := temp.Close(); err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("close source snapshot: %w", err)
	}

	actualSHA256 := hex.EncodeToString(hash.Sum(nil))
	if actualSHA256 != expectedSHA256 {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact checksum does not match")
	}
	destination := filepath.Join(resolvedInput, name)
	if _, err := os.Lstat(destination); err == nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("source artifact snapshot already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return publishtarget.SourceArtifact{}, fmt.Errorf("inspect source snapshot path: %w", err)
	}
	if err := os.Rename(tempPath, destination); err != nil {
		return publishtarget.SourceArtifact{}, fmt.Errorf("publish source snapshot: %w", err)
	}
	return publishtarget.SourceArtifact{
		Name:      name,
		Path:      destination,
		SizeBytes: written,
		SHA256:    actualSHA256,
	}, nil
}

func (v *Verifier) withinAllowedRoot(source string) bool {
	for _, root := range v.roots {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if pathWithin(resolvedRoot, source) {
			return true
		}
	}
	return false
}

func pathWithin(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(relative)
}

func copyContext(ctx context.Context, destination io.Writer, source io.Reader) (int64, error) {
	buffer := make([]byte, 128*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		read, readErr := source.Read(buffer)
		if read > 0 {
			written, writeErr := destination.Write(buffer[:read])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != read {
				return total, io.ErrShortWrite
			}
		}
		if errors.Is(readErr, io.EOF) {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
	}
}
