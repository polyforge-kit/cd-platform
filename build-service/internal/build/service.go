package build

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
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
	FindByRequestID(requestID string) (buildtarget.Job, error)
	List() (buildtarget.JobListSnapshot, error)
	ReadLog(jobID string, after int64, limitBytes int) (buildtarget.LogChunk, error)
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

func (s *Service) Start(_ context.Context, request buildtarget.StartRequest) (buildtarget.Job, error) {
	targetID := strings.TrimSpace(request.TargetID)
	target, ok := s.targets[targetID]
	if !ok {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInvalidTarget,
			Message: fmt.Sprintf("target %q is not configured", targetID),
		}
	}

	ref := request.Ref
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
	requestID := ""
	if request.RequestID != nil {
		requestID = *request.RequestID
		if requestID == "" {
			return buildtarget.Job{}, invalidArgument("request_id must not be empty when provided")
		}
		if err := buildtarget.ValidateRequestID(requestID); err != nil {
			return buildtarget.Job{}, invalidArgument(err.Error())
		}
	}
	input := buildtarget.StartInput{TargetID: target.ID, Ref: ref}
	digest, err := startInputDigest(input)
	if err != nil {
		return buildtarget.Job{}, &buildtarget.BuildError{Code: buildtarget.ErrorInternal, Message: "could not digest build input", Cause: err}
	}

	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if requestID != "" {
		existing, err := s.jobs.FindByRequestID(requestID)
		if err == nil {
			if existing.RequestDigest != digest {
				return buildtarget.Job{}, &buildtarget.BuildError{
					Code: buildtarget.ErrorIdempotencyConflict, Message: "request_id is already bound to different build input",
				}
			}
			return existing, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return buildtarget.Job{}, &buildtarget.BuildError{Code: buildtarget.ErrorInternal, Message: "could not inspect build request history", Cause: err}
		}
	}
	if s.activeJobID != "" {
		return buildtarget.Job{}, &buildtarget.BuildError{
			Code: buildtarget.ErrorBuildBusy, Message: fmt.Sprintf("build %s is already running", s.activeJobID), ActiveJobID: s.activeJobID,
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
		RequestID:    requestID,
		State:        buildtarget.StateRunning,
		Stage:        buildtarget.StageFetching,
		CreatedAt:    now,
		UpdatedAt:    now,
		StartedAt:    &now,
	}
	if requestID != "" {
		job.RequestDigest = digest
		job.Input = &input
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

func (s *Service) List(_ context.Context, request buildtarget.ListRequest) (buildtarget.ListResult, error) {
	limit, states, err := validateListRequest(request)
	if err != nil {
		return buildtarget.ListResult{}, err
	}
	snapshot, err := s.jobs.List()
	if err != nil {
		return buildtarget.ListResult{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorInternal,
			Message: "could not list build jobs",
			Cause:   err,
		}
	}

	items := make([]buildtarget.JobListEntry, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		if len(states) > 0 {
			if _, ok := states[item.Job.State]; !ok {
				continue
			}
		}
		if request.TargetID != "" && item.Job.TargetID != request.TargetID {
			continue
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i].Job, items[j].Job
		if !left.UpdatedAt.Equal(right.UpdatedAt) {
			return left.UpdatedAt.After(right.UpdatedAt)
		}
		if !left.CreatedAt.Equal(right.CreatedAt) {
			return left.CreatedAt.After(right.CreatedAt)
		}
		return left.JobID > right.JobID
	})
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	return buildtarget.ListResult{
		Items:   items,
		HasMore: hasMore,
		Issues:  snapshot.Issues,
	}, nil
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
	artifact := *job.Artifact
	if artifact.ProducerService == "" {
		artifact.ProducerService = "build-service"
	}
	if artifact.ProducerJobID == "" {
		artifact.ProducerJobID = job.JobID
	}
	if artifact.ProducerService != "build-service" || artifact.ProducerJobID != job.JobID {
		return buildtarget.Artifact{}, &buildtarget.BuildError{
			Code: buildtarget.ErrorArtifactNotReady, Message: fmt.Sprintf("artifact identity for job %q is invalid", jobID),
		}
	}
	if err := s.artifacts.Resolve(job.JobID, artifact); err != nil {
		return buildtarget.Artifact{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorArtifactNotReady,
			Message: fmt.Sprintf("artifact for job %q is not available", jobID),
			Cause:   err,
		}
	}
	return artifact, nil
}

func (s *Service) Log(_ context.Context, jobID string, after int64, limitBytes int) (buildtarget.LogChunk, error) {
	jobID = strings.TrimSpace(jobID)
	if err := buildtarget.ValidateJobID(jobID); err != nil {
		return buildtarget.LogChunk{}, invalidArgument("job_id is invalid")
	}
	if after < 0 {
		return buildtarget.LogChunk{}, &buildtarget.BuildError{Code: buildtarget.ErrorInvalidLogOffset, Message: "after must not be negative"}
	}
	if limitBytes == 0 {
		limitBytes = buildtarget.DefaultLogLimitBytes
	}
	if limitBytes < 1 || limitBytes > buildtarget.MaxLogLimitBytes {
		return buildtarget.LogChunk{}, invalidArgument(fmt.Sprintf("limit_bytes must be between 1 and %d", buildtarget.MaxLogLimitBytes))
	}
	chunk, err := s.jobs.ReadLog(jobID, after, limitBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return buildtarget.LogChunk{}, &buildtarget.BuildError{Code: buildtarget.ErrorJobNotFound, Message: fmt.Sprintf("job %q was not found", jobID)}
	case errors.Is(err, buildtarget.ErrLogNotReady):
		return buildtarget.LogChunk{}, &buildtarget.BuildError{Code: buildtarget.ErrorLogNotReady, Message: fmt.Sprintf("log for job %q is not ready", jobID)}
	case errors.Is(err, buildtarget.ErrInvalidLogOffset):
		return buildtarget.LogChunk{}, &buildtarget.BuildError{Code: buildtarget.ErrorInvalidLogOffset, Message: "after is beyond the current log size"}
	case err != nil:
		return buildtarget.LogChunk{}, &buildtarget.BuildError{Code: buildtarget.ErrorInternal, Message: "could not read the build log", Cause: err}
	default:
		return chunk, nil
	}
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
	defer log.Flush()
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
		Log:       log,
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

func validateListRequest(request buildtarget.ListRequest) (int, map[buildtarget.State]struct{}, error) {
	if request.TargetID != strings.TrimSpace(request.TargetID) {
		return 0, nil, invalidArgument("target_id is invalid")
	}
	limit := request.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return 0, nil, invalidArgument("limit must be between 1 and 100")
	}
	if request.States != nil && len(request.States) == 0 {
		return 0, nil, invalidArgument("states must not be empty")
	}
	states := make(map[buildtarget.State]struct{}, len(request.States))
	for _, state := range request.States {
		if !state.Valid() {
			return 0, nil, invalidArgument("states contains an unknown state")
		}
		if _, exists := states[state]; exists {
			return 0, nil, invalidArgument("states must not contain duplicates")
		}
		states[state] = struct{}{}
	}
	return limit, states, nil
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

func startInputDigest(input buildtarget.StartInput) (string, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
