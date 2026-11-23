package jobstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

var (
	jobIDPattern         = regexp.MustCompile(`^job-[A-Za-z0-9-]+$`)
	requestDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Store struct {
	root string
	mu   sync.RWMutex
	now  func() time.Time
}

func New(root string) (*Store, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve job store root: %w", err)
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return nil, fmt.Errorf("create job store root: %w", err)
	}
	return &Store{root: absolute, now: time.Now}, nil
}

func (s *Store) Root() string {
	return s.root
}

func (s *Store) Create(job buildtarget.Job) error {
	if err := validateJobID(job.JobID); err != nil {
		return err
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = job.CreatedAt
	}
	if err := validateJob(job, job.JobID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := s.jobDir(job.JobID)
	if _, err := os.Stat(filepath.Join(dir, "job.json")); err == nil {
		return fmt.Errorf("job %q already exists", job.JobID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect job path: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job directory: %w", err)
	}
	return s.writeLocked(job)
}

func (s *Store) Save(job buildtarget.Job) error {
	if err := validateJobID(job.JobID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, err := s.readLocked(job.JobID)
	if err == nil && sameJobContent(existing, job) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing job: %w", err)
	}
	job.UpdatedAt = s.now().UTC()
	if err := validateJob(job, job.JobID); err != nil {
		return err
	}
	return s.writeLocked(job)
}

func (s *Store) Get(jobID string) (buildtarget.Job, error) {
	if err := validateJobID(jobID); err != nil {
		return buildtarget.Job{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readLocked(jobID)
}

func (s *Store) FindByRequestID(requestID string) (buildtarget.Job, error) {
	if err := buildtarget.ValidateRequestID(requestID); err != nil || requestID == "" {
		return buildtarget.Job{}, os.ErrNotExist
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		return buildtarget.Job{}, fmt.Errorf("list jobs: %w", err)
	}
	var found *buildtarget.Job
	for _, entry := range entries {
		if !entry.IsDir() || !jobIDPattern.MatchString(entry.Name()) {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			return buildtarget.Job{}, fmt.Errorf("read job %s: %w", entry.Name(), err)
		}
		if job.RequestID != requestID {
			continue
		}
		if found != nil {
			return buildtarget.Job{}, fmt.Errorf("request_id %q is not unique", requestID)
		}
		copy := job
		found = &copy
	}
	if found == nil {
		return buildtarget.Job{}, os.ErrNotExist
	}
	return *found, nil
}

func (s *Store) ReadLog(jobID string, after int64, limitBytes int) (buildtarget.LogChunk, error) {
	if err := validateJobID(jobID); err != nil {
		return buildtarget.LogChunk{}, err
	}
	if after < 0 || limitBytes < 1 || limitBytes > buildtarget.MaxLogLimitBytes {
		return buildtarget.LogChunk{}, buildtarget.ErrInvalidLogOffset
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.readLocked(jobID); err != nil {
		return buildtarget.LogChunk{}, err
	}
	jobDir := s.jobDir(jobID)
	path := filepath.Join(jobDir, "build.log")
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return buildtarget.LogChunk{}, buildtarget.ErrLogNotReady
	}
	if err != nil {
		return buildtarget.LogChunk{}, fmt.Errorf("resolve build log: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(jobDir)
	if err != nil || !pathWithin(resolvedRoot, resolved) {
		return buildtarget.LogChunk{}, fmt.Errorf("build log path is outside job directory")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return buildtarget.LogChunk{}, fmt.Errorf("open build log: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return buildtarget.LogChunk{}, fmt.Errorf("build log is not a regular file")
	}
	if after > info.Size() {
		return buildtarget.LogChunk{}, buildtarget.ErrInvalidLogOffset
	}
	readSize := int64(limitBytes)
	if remaining := info.Size() - after; readSize > remaining {
		readSize = remaining
	}
	buffer := make([]byte, int(readSize))
	read, err := file.ReadAt(buffer, after)
	if err != nil && !errors.Is(err, io.EOF) {
		return buildtarget.LogChunk{}, fmt.Errorf("read build log: %w", err)
	}
	next := after + int64(read)
	eof := next >= info.Size()
	text, err := redactPartialLogLines(file, buffer[:read], after, info.Size())
	if err != nil {
		return buildtarget.LogChunk{}, fmt.Errorf("redact build log boundaries: %w", err)
	}
	return buildtarget.LogChunk{Text: text, NextAfter: next, EOF: eof, Truncated: !eof}, nil
}

func redactPartialLogLines(file *os.File, data []byte, after, size int64) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	startsMidLine := false
	if after > 0 {
		previous := []byte{0}
		if _, err := file.ReadAt(previous, after-1); err != nil {
			return "", err
		}
		startsMidLine = previous[0] != '\n'
	}
	endsMidLine := after+int64(len(data)) < size && data[len(data)-1] != '\n'
	start, end := 0, len(data)
	prefix, suffix := "", ""
	if startsMidLine {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			return "[REDACTED]", nil
		}
		start = newline + 1
		prefix = "[REDACTED]\n"
	}
	if endsMidLine {
		newline := bytes.LastIndexByte(data[start:], '\n')
		if newline < 0 {
			return prefix + "[REDACTED]", nil
		}
		end = start + newline + 1
		suffix = "[REDACTED]"
	}
	return prefix + string(data[start:end]) + suffix, nil
}

func (s *Store) List() (buildtarget.JobListSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		return buildtarget.JobListSnapshot{}, fmt.Errorf("list jobs: %w", err)
	}
	snapshot := buildtarget.JobListSnapshot{
		Items: make([]buildtarget.JobListEntry, 0, len(entries)),
	}
	for _, entry := range entries {
		if !entry.IsDir() || !jobIDPattern.MatchString(entry.Name()) {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			snapshot.Issues = append(snapshot.Issues, buildtarget.ListIssue{
				Code:  buildtarget.ListIssueCorruptJob,
				JobID: entry.Name(),
				Path:  filepath.Join(s.jobDir(entry.Name()), "job.json"),
			})
			continue
		}
		snapshot.Items = append(snapshot.Items, buildtarget.JobListEntry{
			Job:          job,
			EvidenceRefs: s.evidenceRefs(job),
		})
	}
	sort.Slice(snapshot.Issues, func(i, j int) bool {
		if snapshot.Issues[i].JobID != snapshot.Issues[j].JobID {
			return snapshot.Issues[i].JobID < snapshot.Issues[j].JobID
		}
		return snapshot.Issues[i].Path < snapshot.Issues[j].Path
	})
	return snapshot, nil
}

func (s *Store) InterruptRunning(now time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	var interrupted []string
	for _, entry := range entries {
		if !entry.IsDir() || !jobIDPattern.MatchString(entry.Name()) {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read job %s: %w", entry.Name(), err)
		}
		if job.State != buildtarget.StateRunning {
			continue
		}
		finished := now.UTC()
		job.State = buildtarget.StateInterrupted
		job.Stage = buildtarget.StageFinished
		job.FinishedAt = &finished
		job.UpdatedAt = finished
		job.Error = &buildtarget.JobError{
			Code:    "interrupted",
			Message: "service restarted while build was running",
		}
		if err := s.writeLocked(job); err != nil {
			return nil, fmt.Errorf("interrupt job %s: %w", job.JobID, err)
		}
		interrupted = append(interrupted, job.JobID)
	}
	sort.Strings(interrupted)
	return interrupted, nil
}

func (s *Store) JobDir(jobID string) (string, error) {
	if err := validateJobID(jobID); err != nil {
		return "", err
	}
	return s.jobDir(jobID), nil
}

func (s *Store) LogPath(jobID string) (string, error) {
	dir, err := s.JobDir(jobID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "build.log"), nil
}

func (s *Store) WorkspacePath(jobID string) (string, error) {
	dir, err := s.JobDir(jobID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "workspace"), nil
}

func (s *Store) writeLocked(job buildtarget.Job) error {
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job: %w", err)
	}
	data = append(data, '\n')

	dir := s.jobDir(job.JobID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".job-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary job record: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)

	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return fmt.Errorf("set temporary job permissions: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return fmt.Errorf("write temporary job record: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return fmt.Errorf("sync temporary job record: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary job record: %w", err)
	}
	if err := os.Rename(tempPath, filepath.Join(dir, "job.json")); err != nil {
		return fmt.Errorf("replace job record: %w", err)
	}
	return nil
}

func (s *Store) readLocked(jobID string) (buildtarget.Job, error) {
	data, err := os.ReadFile(filepath.Join(s.jobDir(jobID), "job.json"))
	if errors.Is(err, os.ErrNotExist) {
		return buildtarget.Job{}, os.ErrNotExist
	}
	if err != nil {
		return buildtarget.Job{}, fmt.Errorf("read job record: %w", err)
	}
	var job buildtarget.Job
	if err := json.Unmarshal(data, &job); err != nil {
		return buildtarget.Job{}, fmt.Errorf("decode job record: %w", err)
	}
	if job.JobID != jobID {
		return buildtarget.Job{}, fmt.Errorf("job record id mismatch")
	}
	if err := validateJob(job, jobID); err != nil {
		return buildtarget.Job{}, err
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = fallbackUpdatedAt(job.CreatedAt, job.StartedAt, job.FinishedAt)
	}
	return job, nil
}

func (s *Store) evidenceRefs(job buildtarget.Job) []buildtarget.EvidenceRef {
	jobDir := s.jobDir(job.JobID)
	refs := make([]buildtarget.EvidenceRef, 0, 3)
	refs = appendExistingRef(refs, buildtarget.EvidenceKindJobRecord, filepath.Join(jobDir, "job.json"), s.root)
	refs = appendExistingRef(refs, buildtarget.EvidenceKindLog, filepath.Join(jobDir, "build.log"), jobDir)
	if job.Artifact != nil {
		artifactRoot := filepath.Join(filepath.Dir(s.root), "artifacts", job.JobID)
		refs = appendExistingRef(refs, buildtarget.EvidenceKindArtifact, job.Artifact.Path, artifactRoot)
	}
	sortEvidenceRefs(refs)
	return refs
}

func appendExistingRef(
	refs []buildtarget.EvidenceRef,
	kind string,
	path string,
	root string,
) []buildtarget.EvidenceRef {
	if path == "" {
		return refs
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return refs
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return refs
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil || !pathWithin(resolvedRoot, resolved) {
		return refs
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return refs
	}
	return append(refs, buildtarget.EvidenceRef{Kind: kind, Path: absolute})
}

func sortEvidenceRefs(refs []buildtarget.EvidenceRef) {
	rank := map[string]int{
		buildtarget.EvidenceKindJobRecord: 0,
		buildtarget.EvidenceKindLog:       1,
		buildtarget.EvidenceKindArtifact:  2,
	}
	sort.Slice(refs, func(i, j int) bool {
		if rank[refs[i].Kind] != rank[refs[j].Kind] {
			return rank[refs[i].Kind] < rank[refs[j].Kind]
		}
		return refs[i].Path < refs[j].Path
	})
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

func validateJob(job buildtarget.Job, expectedID string) error {
	if job.JobID != expectedID {
		return fmt.Errorf("job record id mismatch")
	}
	if !job.State.Valid() {
		return fmt.Errorf("job record has unknown state")
	}
	if !job.Stage.Valid() {
		return fmt.Errorf("job record has unknown stage")
	}
	if job.CreatedAt.IsZero() {
		return fmt.Errorf("job record has zero created_at")
	}
	if job.RequestID == "" {
		if job.RequestDigest != "" || job.Input != nil {
			return fmt.Errorf("job record has incomplete idempotency metadata")
		}
	} else {
		if err := buildtarget.ValidateRequestID(job.RequestID); err != nil || !requestDigestPattern.MatchString(job.RequestDigest) || job.Input == nil {
			return fmt.Errorf("job record has invalid idempotency metadata")
		}
	}
	return nil
}

func fallbackUpdatedAt(created time.Time, started, finished *time.Time) time.Time {
	if finished != nil {
		return finished.UTC()
	}
	if started != nil {
		return started.UTC()
	}
	return created.UTC()
}

func sameJobContent(left, right buildtarget.Job) bool {
	left.UpdatedAt = time.Time{}
	right.UpdatedAt = time.Time{}
	return reflect.DeepEqual(left, right)
}

func (s *Store) jobDir(jobID string) string {
	return filepath.Join(s.root, jobID)
}

func validateJobID(jobID string) error {
	if !jobIDPattern.MatchString(jobID) || strings.Contains(jobID, "..") {
		return fmt.Errorf("invalid job id")
	}
	return nil
}
