package artifact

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

type Store interface {
	Put(ctx context.Context, jobID string, candidate publishtarget.ArtifactCandidate) (publishtarget.PublishedArtifact, error)
	Resolve(jobID string, artifact publishtarget.PublishedArtifact) error
}

type LocalStore struct {
	dataDir     string
	artifactDir string
}

func NewLocalStore(dataDir string) (*LocalStore, error) {
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	artifactDir := filepath.Join(absolute, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		return nil, fmt.Errorf("create artifact directory: %w", err)
	}
	return &LocalStore{dataDir: absolute, artifactDir: artifactDir}, nil
}

func (s *LocalStore) Put(
	ctx context.Context,
	jobID string,
	candidate publishtarget.ArtifactCandidate,
) (publishtarget.PublishedArtifact, error) {
	if err := publishtarget.ValidateJobID(jobID); err != nil {
		return publishtarget.PublishedArtifact{}, err
	}
	if strings.TrimSpace(candidate.FileName) == "" ||
		candidate.FileName == "." ||
		candidate.FileName == ".." ||
		filepath.Base(candidate.FileName) != candidate.FileName {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("invalid artifact file name")
	}

	workspace, err := filepath.Abs(filepath.Join(s.dataDir, "jobs", jobID, "workspace"))
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("resolve workspace: %w", err)
	}
	candidateAbsolute, err := filepath.Abs(candidate.Path)
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("resolve artifact candidate path: %w", err)
	}
	resolvedCandidate, err := filepath.EvalSymlinks(candidateAbsolute)
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("resolve artifact candidate: %w", err)
	}
	resolvedWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("resolve workspace: %w", err)
	}
	if !pathWithin(resolvedWorkspace, resolvedCandidate) {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("artifact candidate is outside workspace")
	}
	info, err := os.Stat(resolvedCandidate)
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("stat artifact candidate: %w", err)
	}
	if !info.Mode().IsRegular() {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("artifact candidate is not a regular file")
	}
	if info.Size() <= 0 {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("artifact candidate is empty")
	}

	destinationDir := filepath.Join(s.artifactDir, jobID)
	if err := os.MkdirAll(destinationDir, 0o700); err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("create artifact destination: %w", err)
	}
	source, err := os.Open(resolvedCandidate)
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("open artifact candidate: %w", err)
	}
	defer source.Close()

	temp, err := os.CreateTemp(destinationDir, ".artifact-*.tmp")
	if err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("create artifact temporary file: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return publishtarget.PublishedArtifact{}, fmt.Errorf("set artifact permissions: %w", err)
	}

	hash := sha256.New()
	written, err := copyContext(ctx, io.MultiWriter(temp, hash), source)
	if err != nil {
		temp.Close()
		return publishtarget.PublishedArtifact{}, fmt.Errorf("copy artifact: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return publishtarget.PublishedArtifact{}, fmt.Errorf("sync artifact: %w", err)
	}
	if err := temp.Close(); err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("close artifact: %w", err)
	}

	destination := filepath.Join(destinationDir, candidate.FileName)
	if err := os.Rename(tempPath, destination); err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("publish artifact: %w", err)
	}
	contentType := candidate.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	result := publishtarget.PublishedArtifact{
		ProducerService: "publish-service",
		ProducerJobID:   jobID,
		Name:            candidate.FileName,
		Path:            destination,
		SizeBytes:       written,
		SHA256:          hex.EncodeToString(hash.Sum(nil)),
		ContentType:     contentType,
	}
	if err := s.Resolve(jobID, result); err != nil {
		return publishtarget.PublishedArtifact{}, fmt.Errorf("verify stored artifact: %w", err)
	}
	return result, nil
}

func (s *LocalStore) Resolve(jobID string, artifact publishtarget.PublishedArtifact) error {
	if err := publishtarget.ValidateJobID(jobID); err != nil {
		return err
	}
	absolute, err := filepath.Abs(artifact.Path)
	if err != nil {
		return fmt.Errorf("resolve artifact path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return fmt.Errorf("resolve stored artifact: %w", err)
	}
	root := filepath.Join(s.artifactDir, jobID)
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve artifact root: %w", err)
	}
	if !pathWithin(resolvedRoot, resolved) {
		return fmt.Errorf("artifact path is outside artifact store")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("stat artifact: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != artifact.SizeBytes || artifact.SizeBytes <= 0 {
		return fmt.Errorf("artifact metadata does not match file")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return fmt.Errorf("open artifact: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return fmt.Errorf("hash artifact: %w", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
		return fmt.Errorf("artifact checksum does not match metadata")
	}
	return nil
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
