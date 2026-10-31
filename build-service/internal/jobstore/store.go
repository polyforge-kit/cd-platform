package jobstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

var jobIDPattern = regexp.MustCompile(`^job-[A-Za-z0-9-]+$`)

type Store struct {
	root string
	mu   sync.RWMutex
}

func New(root string) (*Store, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve job store root: %w", err)
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return nil, fmt.Errorf("create job store root: %w", err)
	}
	return &Store{root: absolute}, nil
}

func (s *Store) Root() string {
	return s.root
}

func (s *Store) Create(job buildtarget.Job) error {
	if err := validateJobID(job.JobID); err != nil {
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

func (s *Store) List() ([]buildtarget.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	jobs := make([]buildtarget.Job, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !jobIDPattern.MatchString(entry.Name()) {
			continue
		}
		job, err := s.readLocked(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read job %s: %w", entry.Name(), err)
		}
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})
	return jobs, nil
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
	return job, nil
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
