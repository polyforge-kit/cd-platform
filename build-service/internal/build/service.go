package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/secure"
)

const authHeaderEnv = "BUILD_GIT_AUTH_HEADER"

type JobRepository interface {
	Create(job buildtarget.Job) error
	Save(job buildtarget.Job) error
	Get(jobID string) (buildtarget.Job, error)
	WorkspacePath(jobID string) (string, error)
	LogPath(jobID string) (string, error)
}

type SourceFetcher interface {
	Fetch(ctx context.Context, source buildtarget.SourceConfig, ref, workspace string, log io.Writer) (string, error)
}

type ArtifactStore interface {
	Put(ctx context.Context, jobID string, candidate buildtarget.ArtifactCandidate) (buildtarget.Artifact, error)
	Resolve(jobID string, artifact buildtarget.Artifact) error
}

type Options struct {
	BuildTimeout time.Duration
	Now          func() time.Time
	NewJobID     func() (string, error)
}

type Service struct {
	targets   map[string]buildtarget.Target
	jobs      JobRepository
	source    SourceFetcher
	plugins   buildtarget.PluginResolver
	artifacts ArtifactStore
	timeout   time.Duration
	now       func() time.Time
	newJobID  func() (string, error)

	activeMu    sync.Mutex
	activeJobID string
	wg          sync.WaitGroup
}

func NewService(
	targets []buildtarget.Target,
	jobs JobRepository,
	source SourceFetcher,
	plugins buildtarget.PluginResolver,
	artifacts ArtifactStore,
	options Options,
) (*Service, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	if jobs == nil || source == nil || plugins == nil || artifacts == nil {
		return nil, fmt.Errorf("service dependencies are required")
	}
	if options.BuildTimeout <= 0 {
		options.BuildTimeout = 30 * time.Minute
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.NewJobID == nil {
		options.NewJobID = newJobID
	}

	catalog := make(map[string]buildtarget.Target, len(targets))
	for _, target := range targets {
		if _, exists := catalog[target.ID]; exists {
			return nil, fmt.Errorf("duplicate target %q", target.ID)
		}
		catalog[target.ID] = target
	}
	return &Service{
		targets:   catalog,
		jobs:      jobs,
		source:    source,
		plugins:   plugins,
		artifacts: artifacts,
		timeout:   options.BuildTimeout,
		now:       options.Now,
		newJobID:  options.NewJobID,
	}, nil
}

func (s *Service) Start(_ context.Context, targetID, ref string) (buildtarget.Job, error) {
	targetID = strings.TrimSpace(targetID)
	target, ok := s.targets[targetID]
	if !ok {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInvalidTarget,
			Message: fmt.Sprintf("target %q is not configured", targetID),
		}
	}

	if ref != "" {
		if err := validateRequestedRef(ref); err != nil {
			return buildtarget.Job{}, &buildtarget.BuildError{
				Code:    buildtarget.ErrorInvalidArgument,
				Message: err.Error(),
			}
		}
	} else {
		ref = target.Source.Ref
	}

	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeJobID != "" {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildBusy,
			Message: fmt.Sprintf("build %s is already running", s.activeJobID),
		}
	}

	id, err := s.newJobID()
	if err != nil {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInternal,
			Message: "could not create a job id",
			Cause:   err,
		}
	}
	now := s.now().UTC()
	job := buildtarget.Job{
		Version:      1,
		JobID:        id,
		TargetID:     target.ID,
		PluginID:     target.Plugin,
		RequestedRef: ref,
		State:        buildtarget.StateRunning,
		Stage:        buildtarget.StageFetching,
		CreatedAt:    now,
		StartedAt:    &now,
	}
	if err := s.jobs.Create(job); err != nil {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInternal,
			Message: "could not persist the build job",
			Cause:   err,
		}
	}

	s.activeJobID = job.JobID
	s.wg.Add(1)
	go s.run(job, target)
	return job, nil
}

func (s *Service) Status(_ context.Context, jobID string) (buildtarget.Job, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return buildtarget.Job{}, invalidArgument("job_id is required")
	}
	job, err := s.jobs.Get(jobID)
	if errors.Is(err, os.ErrNotExist) {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorJobNotFound,
			Message: fmt.Sprintf("job %q was not found", jobID),
		}
	}
	if err != nil {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInternal,
			Message: "could not read the build job",
			Cause:   err,
		}
	}
	return job, nil
}

func (s *Service) Artifact(_ context.Context, jobID string) (buildtarget.Artifact, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return buildtarget.Artifact{}, invalidArgument("job_id is required")
	}
	job, err := s.Status(context.Background(), jobID)
	if err != nil {
		return buildtarget.Artifact{}, err
	}
	if job.State != buildtarget.StateSucceeded || job.Artifact == nil {
		return buildtarget.Artifact{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorArtifactNotReady,
			Message: fmt.Sprintf("job %q has no ready artifact", jobID),
		}
	}
	if err := s.artifacts.Resolve(job.JobID, *job.Artifact); err != nil {
		return buildtarget.Artifact{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorArtifactNotReady,
			Message: fmt.Sprintf("artifact for job %q is not available", jobID),
			Cause:   err,
		}
	}
	return *job.Artifact, nil
}

// Wait blocks until all builds started by this service finish.
func (s *Service) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) run(job buildtarget.Job, target buildtarget.Target) {
	defer s.wg.Done()
	defer s.release(job.JobID)

	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()

	logPath, err := s.jobs.LogPath(job.JobID)
	if err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not resolve the build log", nil)
		return
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not open the build log", nil)
		return
	}
	defer logFile.Close()

	workspace, err := s.jobs.WorkspacePath(job.JobID)
	if err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not resolve the build workspace", nil)
		return
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not create the build workspace", nil)
		return
	}

	secrets := sourceSecrets(target.Source)
	log := secure.NewRedactingWriter(logFile, secrets...)
	fmt.Fprintf(log, "build %s target=%s plugin=%s ref=%s\n", job.JobID, job.TargetID, job.PluginID, job.RequestedRef)

	commit, err := s.source.Fetch(ctx, target.Source, job.RequestedRef, workspace, log)
	if err != nil {
		code, message := safeFailure(err, buildtarget.ErrorBuildFailed)
		s.fail(&job, code, message, secrets)
		return
	}
	job.ResolvedCommit = commit
	job.Stage = buildtarget.StageBuilding
	if err := s.jobs.Save(job); err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not persist build progress", secrets)
		return
	}

	plugin, err := s.plugins.Resolve(target.Plugin)
	if err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "configured build plugin is unavailable", secrets)
		return
	}
	pluginEnv := secure.WithoutEnv(os.Environ(), target.Source.TokenEnv, authHeaderEnv)
	candidate, err := plugin.Build(ctx, buildtarget.BuildRequest{
		TargetID:  target.ID,
		Workspace: workspace,
		SourceRef: job.RequestedRef,
		CommitSHA: job.ResolvedCommit,
		Settings:  target.Settings,
		Log:       secure.NewRedactingWriter(logFile, secrets...),
		Env:       pluginEnv,
	})
	if err != nil {
		code, message := safeFailure(err, buildtarget.ErrorBuildFailed)
		s.fail(&job, code, message, secrets)
		return
	}

	job.Stage = buildtarget.StageStoringArtifact
	if err := s.jobs.Save(job); err != nil {
		s.fail(&job, buildtarget.ErrorInternal, "could not persist build progress", secrets)
		return
	}
	artifact, err := s.artifacts.Put(ctx, job.JobID, candidate)
	if err != nil {
		s.fail(&job, buildtarget.ErrorBuildFailed, "could not store the build artifact", secrets)
		return
	}
	if err := s.artifacts.Resolve(job.JobID, artifact); err != nil {
		s.fail(&job, buildtarget.ErrorBuildFailed, "stored artifact failed integrity validation", secrets)
		return
	}

	now := s.now().UTC()
	job.State = buildtarget.StateSucceeded
	job.Stage = buildtarget.StageFinished
	job.FinishedAt = &now
	job.Artifact = &artifact
	if err := s.jobs.Save(job); err != nil {
		fmt.Fprintf(log, "could not persist successful job state: %s\n", redact(err.Error(), secrets...))
	}
}

func (s *Service) fail(job *buildtarget.Job, code, message string, secrets []string) {
	now := s.now().UTC()
	job.State = buildtarget.StateFailed
	job.FinishedAt = &now
	job.Error = &buildtarget.JobError{
		Code:    code,
		Message: redact(message, secrets...),
	}
	_ = s.jobs.Save(*job)
}

func (s *Service) release(jobID string) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if s.activeJobID == jobID {
		s.activeJobID = ""
	}
}

func sourceSecrets(source buildtarget.SourceConfig) []string {
	if source.TokenEnv == "" {
		return nil
	}
	token := os.Getenv(source.TokenEnv)
	if token == "" {
		return nil
	}
	return []string{token}
}

func safeFailure(err error, fallbackCode string) (string, string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return fallbackCode, "build timed out"
	}
	if errors.Is(err, context.Canceled) {
		return fallbackCode, "build was canceled"
	}
	var coded buildtarget.CodedError
	if errors.As(err, &coded) {
		message := coded.Error()
		if message == "" {
			message = "build failed"
		}
		return coded.ErrorCode(), message
	}
	return fallbackCode, "build failed"
}

func invalidArgument(message string) error {
	return &buildtarget.BuildError{
		Code:    buildtarget.ErrorInvalidArgument,
		Message: message,
	}
}

func validateRequestedRef(ref string) error {
	if strings.TrimSpace(ref) != ref || strings.HasPrefix(ref, "-") {
		return fmt.Errorf("ref is invalid")
	}
	if strings.ContainsAny(ref, "\x00\r\n\t ") {
		return fmt.Errorf("ref contains invalid characters")
	}
	return nil
}

func redact(value string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	return value
}

func newJobID() (string, error) {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(random[:]), nil
}
