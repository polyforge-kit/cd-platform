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
	"regexp"
	"strings"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

var jobIDPattern = regexp.MustCompile(`^job-[A-Za-z0-9-]+$`)

type Store struct {
	dataDir     string
	artifactDir string
}

func NewLocalStore(dataDir string) (*Store, error) {
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	artifactDir := filepath.Join(absolute, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		return nil, fmt.Errorf("create artifact directory: %w", err)
	}
	return &Store{dataDir: absolute, artifactDir: artifactDir}, nil
}

func (s *Store) Put(ctx context.Context, jobID string, candidate buildtarget.ArtifactCandidate) (buildtarget.Artifact, error) {
	if !jobIDPattern.MatchString(jobID) || strings.Contains(jobID, "..") {
		return buildtarget.Artifact{}, fmt.Errorf("invalid job id")
	}
	if strings.TrimSpace(candidate.FileName) == "" || filepath.Base(candidate.FileName) != candidate.FileName {
		return buildtarget.Artifact{}, fmt.Errorf("invalid artifact file name")
	}

	workspace, err := filepath.Abs(filepath.Join(s.dataDir, "jobs", jobID, "workspace"))
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("resolve workspace: %w", err)
	}
	resolvedCandidate, err := filepath.EvalSymlinks(candidate.Path)
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("resolve artifact candidate: %w", err)
	}
	resolvedWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("resolve workspace: %w", err)
	}
	if !pathWithin(resolvedWorkspace, resolvedCandidate) {
		return buildtarget.Artifact{}, fmt.Errorf("artifact candidate is outside workspace")
	}
	info, err := os.Stat(resolvedCandidate)
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("stat artifact candidate: %w", err)
	}
	if !info.Mode().IsRegular() {
		return buildtarget.Artifact{}, fmt.Errorf("artifact candidate is not a regular file")
	}
	if info.Size() <= 0 {
		return buildtarget.Artifact{}, fmt.Errorf("artifact candidate is empty")
	}

	destinationDir := filepath.Join(s.artifactDir, jobID)
	if err := os.MkdirAll(destinationDir, 0o700); err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("create artifact destination: %w", err)
	}
	source, err := os.Open(resolvedCandidate)
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("open artifact candidate: %w", err)
	}
	defer source.Close()

	temp, err := os.CreateTemp(destinationDir, ".artifact-*.tmp")
	if err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("create artifact temporary file: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return buildtarget.Artifact{}, fmt.Errorf("set artifact permissions: %w", err)
	}

	hash := sha256.New()
	written, err := copyContext(ctx, io.MultiWriter(temp, hash), source)
	if err != nil {
		temp.Close()
		return buildtarget.Artifact{}, fmt.Errorf("copy artifact: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return buildtarget.Artifact{}, fmt.Errorf("sync artifact: %w", err)
	}
	if err := temp.Close(); err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("close artifact: %w", err)
	}

	destination := filepath.Join(destinationDir, candidate.FileName)
	if err := os.Rename(tempPath, destination); err != nil {
		return buildtarget.Artifact{}, fmt.Errorf("publish artifact: %w", err)
	}
	contentType := candidate.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return buildtarget.Artifact{
		ProducerService: "build-service",
		ProducerJobID:   jobID,
		Name:            candidate.FileName,
		Path:            destination,
		SizeBytes:       written,
		SHA256:          hex.EncodeToString(hash.Sum(nil)),
		ContentType:     contentType,
	}, nil
}

func (s *Store) Resolve(jobID string, artifact buildtarget.Artifact) error {
	if !jobIDPattern.MatchString(jobID) || strings.Contains(jobID, "..") {
		return fmt.Errorf("invalid job id")
	}
	absolute, err := filepath.Abs(artifact.Path)
	if err != nil {
		return fmt.Errorf("resolve artifact path: %w", err)
	}
	root := filepath.Join(s.artifactDir, jobID)
	if !pathWithin(root, absolute) {
		return fmt.Errorf("artifact path is outside artifact store")
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return fmt.Errorf("stat artifact: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != artifact.SizeBytes {
		return fmt.Errorf("artifact metadata does not match file")
	}
	file, err := os.Open(absolute)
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
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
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
