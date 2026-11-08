package jobstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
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

func (s *Store) Create(job publishtarget.Job) error {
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

func (s *Store) Save(job publishtarget.Job) error {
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

func (s *Store) Get(jobID string) (publishtarget.Job, error) {
	if err := validateJobID(jobID); err != nil {
		return publishtarget.Job{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readLocked(jobID)
}

func (s *Store) List() (publishtarget.JobListSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		return publishtarget.JobListSnapshot{}, fmt.Errorf("list jobs: %w", err)
	}
	snapshot := publishtarget.JobListSnapshot{
		Items: make([]publishtarget.JobListEntry, 0, len(entries)),
	}
	for _, entry := range entries {
		if !entry.IsDir() || publishtarget.ValidateJobID(entry.Name()) != nil {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			snapshot.Issues = append(snapshot.Issues, publishtarget.ListIssue{
				Code:  publishtarget.ListIssueCorruptJob,
				JobID: entry.Name(),
				Path:  filepath.Join(s.jobDir(entry.Name()), "job.json"),
			})
			continue
		}
		snapshot.Items = append(snapshot.Items, publishtarget.JobListEntry{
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
		if !entry.IsDir() || publishtarget.ValidateJobID(entry.Name()) != nil {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read job %s: %w", entry.Name(), err)
		}
		if job.State != publishtarget.StateRunning {
			continue
		}
		finished := now.UTC()
		job.State = publishtarget.StateInterrupted
		job.Stage = publishtarget.StageFinished
		job.FinishedAt = &finished
		job.UpdatedAt = finished
		job.Error = &publishtarget.JobError{
			Code:    "interrupted",
			Message: "service restarted while publish was running",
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
	return filepath.Join(dir, "publish.log"), nil
}

func (s *Store) WorkspacePath(jobID string) (string, error) {
	dir, err := s.JobDir(jobID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "workspace"), nil
}

func (s *Store) writeLocked(job publishtarget.Job) error {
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

func (s *Store) readLocked(jobID string) (publishtarget.Job, error) {
	data, err := os.ReadFile(filepath.Join(s.jobDir(jobID), "job.json"))
	if errors.Is(err, os.ErrNotExist) {
		return publishtarget.Job{}, os.ErrNotExist
	}
	if err != nil {
		return publishtarget.Job{}, fmt.Errorf("read job record: %w", err)
	}
	var job publishtarget.Job
	if err := json.Unmarshal(data, &job); err != nil {
		return publishtarget.Job{}, fmt.Errorf("decode job record: %w", err)
	}
	if job.JobID != jobID {
		return publishtarget.Job{}, fmt.Errorf("job record id mismatch")
	}
	if err := validateJob(job, jobID); err != nil {
		return publishtarget.Job{}, err
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = fallbackUpdatedAt(job.CreatedAt, job.StartedAt, job.FinishedAt)
	}
	return job, nil
}

func (s *Store) evidenceRefs(job publishtarget.Job) []publishtarget.EvidenceRef {
	jobDir := s.jobDir(job.JobID)
	refs := make([]publishtarget.EvidenceRef, 0, 4)
	refs = appendExistingRef(refs, publishtarget.EvidenceKindJobRecord, filepath.Join(jobDir, "job.json"), s.root)
	refs = appendExistingRef(refs, publishtarget.EvidenceKindLog, filepath.Join(jobDir, "publish.log"), jobDir)
	if job.SourceArtifact != nil {
		refs = appendExistingRef(refs, publishtarget.EvidenceKindArtifact, job.SourceArtifact.Path, filepath.Join(jobDir, "workspace"))
	}
	if job.PublishedArtifact != nil {
		artifactRoot := filepath.Join(filepath.Dir(s.root), "artifacts", job.JobID)
		refs = appendExistingRef(refs, publishtarget.EvidenceKindArtifact, job.PublishedArtifact.Path, artifactRoot)
	}
	sortEvidenceRefs(refs)
	return refs
}

func appendExistingRef(
	refs []publishtarget.EvidenceRef,
	kind string,
	path string,
	root string,
) []publishtarget.EvidenceRef {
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
	return append(refs, publishtarget.EvidenceRef{Kind: kind, Path: absolute})
}

func sortEvidenceRefs(refs []publishtarget.EvidenceRef) {
	rank := map[string]int{
		publishtarget.EvidenceKindJobRecord: 0,
		publishtarget.EvidenceKindLog:       1,
		publishtarget.EvidenceKindArtifact:  2,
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

func validateJob(job publishtarget.Job, expectedID string) error {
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

func sameJobContent(left, right publishtarget.Job) bool {
	left.UpdatedAt = time.Time{}
	right.UpdatedAt = time.Time{}
	return reflect.DeepEqual(left, right)
}

func (s *Store) jobDir(jobID string) string {
	return filepath.Join(s.root, jobID)
}

func validateJobID(jobID string) error {
	return publishtarget.ValidateJobID(jobID)
}
