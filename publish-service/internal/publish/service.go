package publish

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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/secure"
)

type JobRepository interface {
	Create(job publishtarget.Job) error
	Save(job publishtarget.Job) error
	Get(jobID string) (publishtarget.Job, error)
	FindByRequestID(requestID string) (publishtarget.Job, error)
	List() (publishtarget.JobListSnapshot, error)
	ReadLog(jobID string, after int64, limitBytes int) (publishtarget.LogChunk, error)
	WorkspacePath(jobID string) (string, error)
	LogPath(jobID string) (string, error)
}

type SourceIntake interface {
	Intake(
		ctx context.Context,
		sourcePath string,
		expectedSHA256 string,
		workspace string,
	) (publishtarget.SourceArtifact, error)
}

type ArtifactStore interface {
	Put(
		ctx context.Context,
		jobID string,
		candidate publishtarget.ArtifactCandidate,
	) (publishtarget.PublishedArtifact, error)
	Resolve(jobID string, artifact publishtarget.PublishedArtifact) error
}

type Options struct {
	PublishTimeout time.Duration
	Now            func() time.Time
	NewJobID       func() (string, error)
	Environment    func() []string
}

type Service struct {
	targets     map[string]publishtarget.Target
	jobs        JobRepository
	source      SourceIntake
	plugins     publishtarget.PluginResolver
	artifacts   ArtifactStore
	timeout     time.Duration
	now         func() time.Time
	newJobID    func() (string, error)
	environment func() []string

	activeMu    sync.Mutex
	activeJobID string
	wg          sync.WaitGroup
}

func New(
	targets []publishtarget.Target,
	jobs JobRepository,
	source SourceIntake,
	plugins publishtarget.PluginResolver,
	artifacts ArtifactStore,
	options Options,
) (*Service, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("at least one target is required")
	}
	if jobs == nil || source == nil || plugins == nil || artifacts == nil {
		return nil, fmt.Errorf("service dependencies are required")
	}
	if options.PublishTimeout <= 0 {
		options.PublishTimeout = time.Hour
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.NewJobID == nil {
		options.NewJobID = newJobID
	}
	if options.Environment == nil {
		options.Environment = os.Environ
	}

	catalog := make(map[string]publishtarget.Target, len(targets))
	for _, target := range targets {
		if _, exists := catalog[target.ID]; exists {
			return nil, fmt.Errorf("duplicate target %q", target.ID)
		}
		catalog[target.ID] = target
	}
	return &Service{
		targets:     catalog,
		jobs:        jobs,
		source:      source,
		plugins:     plugins,
		artifacts:   artifacts,
		timeout:     options.PublishTimeout,
		now:         options.Now,
		newJobID:    options.NewJobID,
		environment: options.Environment,
	}, nil
}

func (s *Service) Start(_ context.Context, request publishtarget.StartRequest) (publishtarget.Job, error) {
	targetID := strings.TrimSpace(request.TargetID)
	target, ok := s.targets[targetID]
	if !ok {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorInvalidTarget,
			Message: fmt.Sprintf("target %q is not configured", targetID),
		}
	}
	if err := publishtarget.ValidateVersion(request.ReleaseVersion); err != nil {
		return publishtarget.Job{}, invalidArgument(err.Error())
	}
	if err := publishtarget.ValidateSHA256(request.ArtifactSHA256); err != nil {
		return publishtarget.Job{}, invalidArgument(err.Error())
	}
	if strings.TrimSpace(request.ArtifactPath) != request.ArtifactPath ||
		request.ArtifactPath == "" ||
		!filepath.IsAbs(request.ArtifactPath) {
		return publishtarget.Job{}, invalidArgument("artifact_path must be an absolute path")
	}
	requestID := ""
	if request.RequestID != nil {
		requestID = *request.RequestID
		if requestID == "" {
			return publishtarget.Job{}, invalidArgument("request_id must not be empty when provided")
		}
		if err := publishtarget.ValidateRequestID(requestID); err != nil {
			return publishtarget.Job{}, invalidArgument(err.Error())
		}
	}
	input := publishtarget.StartInput{
		TargetID: target.ID, ArtifactPath: request.ArtifactPath, ArtifactSHA256: request.ArtifactSHA256, ReleaseVersion: request.ReleaseVersion,
	}
	digest, err := startInputDigest(input)
	if err != nil {
		return publishtarget.Job{}, &publishtarget.PublishError{Code: publishtarget.ErrorInternal, Message: "could not digest publish input", Cause: err}
	}

	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if requestID != "" {
		existing, err := s.jobs.FindByRequestID(requestID)
		if err == nil {
			if existing.RequestDigest != digest {
				return publishtarget.Job{}, &publishtarget.PublishError{
					Code: publishtarget.ErrorIdempotencyConflict, Message: "request_id is already bound to different publish input",
				}
			}
			return existing, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return publishtarget.Job{}, &publishtarget.PublishError{Code: publishtarget.ErrorInternal, Message: "could not inspect publish request history", Cause: err}
		}
	}
	if s.activeJobID != "" {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code: publishtarget.ErrorPublishBusy, Message: fmt.Sprintf("publish %s is already running", s.activeJobID), ActiveJobID: s.activeJobID,
		}
	}

	id, err := s.newJobID()
	if err != nil {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorInternal,
			Message: "could not create a publish job id",
			Cause:   err,
		}
	}
	now := s.now().UTC()
	job := publishtarget.Job{
		Version:        1,
		JobID:          id,
		TargetID:       target.ID,
		PluginID:       target.Plugin,
		ReleaseVersion: request.ReleaseVersion,
		RequestID:      requestID,
		State:          publishtarget.StateRunning,
		Stage:          publishtarget.StageVerifyingArtifact,
		CreatedAt:      now,
		UpdatedAt:      now,
		StartedAt:      &now,
	}
	if requestID != "" {
		job.RequestDigest = digest
		job.Input = &input
	}
	if err := s.jobs.Create(job); err != nil {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorInternal,
			Message: "could not persist the publish job",
			Cause:   err,
		}
	}

	s.activeJobID = job.JobID
	s.wg.Add(1)
	go s.run(job, target, request)
	return job, nil
}

func (s *Service) Status(_ context.Context, jobID string) (publishtarget.Job, error) {
	jobID = strings.TrimSpace(jobID)
	if err := publishtarget.ValidateJobID(jobID); err != nil {
		return publishtarget.Job{}, invalidArgument("job_id is invalid")
	}
	job, err := s.jobs.Get(jobID)
	if errors.Is(err, os.ErrNotExist) {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorJobNotFound,
			Message: fmt.Sprintf("job %q was not found", jobID),
		}
	}
	if err != nil {
		return publishtarget.Job{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorInternal,
			Message: "could not read the publish job",
			Cause:   err,
		}
	}
	return job, nil
}

func (s *Service) List(_ context.Context, request publishtarget.ListRequest) (publishtarget.ListResult, error) {
	limit, states, err := validateListRequest(request)
	if err != nil {
		return publishtarget.ListResult{}, err
	}
	snapshot, err := s.jobs.List()
	if err != nil {
		return publishtarget.ListResult{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorInternal,
			Message: "could not list publish jobs",
			Cause:   err,
		}
	}

	items := make([]publishtarget.JobListEntry, 0, len(snapshot.Items))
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
	return publishtarget.ListResult{
		Items:   items,
		HasMore: hasMore,
		Issues:  snapshot.Issues,
	}, nil
}

func (s *Service) Artifact(ctx context.Context, jobID string) (publishtarget.PublishedArtifact, error) {
	job, err := s.Status(ctx, jobID)
	if err != nil {
		return publishtarget.PublishedArtifact{}, err
	}
	if job.State != publishtarget.StateSucceeded || job.PublishedArtifact == nil {
		return publishtarget.PublishedArtifact{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorArtifactNotReady,
			Message: fmt.Sprintf("job %q has no ready artifact", job.JobID),
		}
	}
	artifact := *job.PublishedArtifact
	if artifact.ProducerService == "" {
		artifact.ProducerService = "publish-service"
	}
	if artifact.ProducerJobID == "" {
		artifact.ProducerJobID = job.JobID
	}
	if artifact.ProducerService != "publish-service" || artifact.ProducerJobID != job.JobID {
		return publishtarget.PublishedArtifact{}, &publishtarget.PublishError{
			Code: publishtarget.ErrorArtifactNotReady, Message: fmt.Sprintf("artifact identity for job %q is invalid", jobID),
		}
	}
	if err := s.artifacts.Resolve(job.JobID, artifact); err != nil {
		return publishtarget.PublishedArtifact{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorArtifactNotReady,
			Message: fmt.Sprintf("artifact for job %q is not available", jobID),
			Cause:   err,
		}
	}
	return artifact, nil
}

func (s *Service) Log(_ context.Context, jobID string, after int64, limitBytes int) (publishtarget.LogChunk, error) {
	jobID = strings.TrimSpace(jobID)
	if err := publishtarget.ValidateJobID(jobID); err != nil {
		return publishtarget.LogChunk{}, invalidArgument("job_id is invalid")
	}
	if after < 0 {
		return publishtarget.LogChunk{}, &publishtarget.PublishError{Code: publishtarget.ErrorInvalidLogOffset, Message: "after must not be negative"}
	}
	if limitBytes == 0 {
		limitBytes = publishtarget.DefaultLogLimitBytes
	}
	if limitBytes < 1 || limitBytes > publishtarget.MaxLogLimitBytes {
		return publishtarget.LogChunk{}, invalidArgument(fmt.Sprintf("limit_bytes must be between 1 and %d", publishtarget.MaxLogLimitBytes))
	}
	chunk, err := s.jobs.ReadLog(jobID, after, limitBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return publishtarget.LogChunk{}, &publishtarget.PublishError{Code: publishtarget.ErrorJobNotFound, Message: fmt.Sprintf("job %q was not found", jobID)}
	case errors.Is(err, publishtarget.ErrLogNotReady):
		return publishtarget.LogChunk{}, &publishtarget.PublishError{Code: publishtarget.ErrorLogNotReady, Message: fmt.Sprintf("log for job %q is not ready", jobID)}
	case errors.Is(err, publishtarget.ErrInvalidLogOffset):
		return publishtarget.LogChunk{}, &publishtarget.PublishError{Code: publishtarget.ErrorInvalidLogOffset, Message: "after is beyond the current log size"}
	case err != nil:
		return publishtarget.LogChunk{}, &publishtarget.PublishError{Code: publishtarget.ErrorInternal, Message: "could not read the publish log", Cause: err}
	default:
		return chunk, nil
	}
}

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

func (s *Service) run(job publishtarget.Job, target publishtarget.Target, request publishtarget.StartRequest) {
	defer s.wg.Done()
	defer s.release(job.JobID)

	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()

	logPath, err := s.jobs.LogPath(job.JobID)
	if err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not resolve the publish log", nil, nil)
		return
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not open the publish log", nil, nil)
		return
	}
	defer logFile.Close()

	plugin, err := s.plugins.Resolve(target.Plugin)
	if err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "configured publish plugin is unavailable", nil, logFile)
		return
	}
	parentEnv := s.environment()
	extraNames, err := environmentNames(plugin, target.Settings)
	if err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "configured publish environment is invalid", nil, logFile)
		return
	}
	secrets := append(secure.SensitiveValues(parentEnv), pluginSecrets(plugin, target.Settings, parentEnv)...)
	pluginEnv := secure.Environment(parentEnv, extraNames...)
	log := secure.NewRedactingWriter(logFile, secrets...)
	defer log.Flush()

	fmt.Fprintf(log, "publish %s target=%s plugin=%s version=%s\n",
		job.JobID, job.TargetID, job.PluginID, job.ReleaseVersion)

	workspace, err := s.jobs.WorkspacePath(job.JobID)
	if err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not resolve the publish workspace", secrets, log)
		return
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not create the publish workspace", secrets, log)
		return
	}

	sourceArtifact, err := s.source.Intake(ctx, request.ArtifactPath, request.ArtifactSHA256, workspace)
	if err != nil {
		code, message := failure(err, publishtarget.ErrorSourceArtifactInvalid, secrets)
		s.fail(&job, code, message, secrets, log)
		return
	}
	job.SourceArtifact = &sourceArtifact
	job.Stage = publishtarget.StagePublishing
	if err := s.jobs.Save(job); err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not persist publish progress", secrets, log)
		return
	}

	candidate, err := plugin.Publish(ctx, publishtarget.PublishRequest{
		TargetID:       target.ID,
		ReleaseVersion: job.ReleaseVersion,
		SourceArtifact: sourceArtifact,
		Workspace:      workspace,
		Settings:       target.Settings,
		Log:            log,
		Env:            pluginEnv,
	})
	if err != nil {
		code, message := failure(err, publishtarget.ErrorPublishFailed, secrets)
		s.fail(&job, code, message, secrets, log)
		return
	}

	job.Stage = publishtarget.StageStoringArtifact
	if err := s.jobs.Save(job); err != nil {
		s.fail(&job, publishtarget.ErrorInternal, "could not persist publish progress", secrets, log)
		return
	}
	published, err := s.artifacts.Put(ctx, job.JobID, candidate)
	if err != nil {
		s.fail(&job, publishtarget.ErrorPublishFailed, "could not store the published artifact", secrets, log)
		return
	}
	published.Version = job.ReleaseVersion
	if err := s.artifacts.Resolve(job.JobID, published); err != nil {
		s.fail(&job, publishtarget.ErrorPublishFailed, "stored artifact failed integrity validation", secrets, log)
		return
	}

	now := s.now().UTC()
	job.State = publishtarget.StateSucceeded
	job.Stage = publishtarget.StageFinished
	job.FinishedAt = &now
	job.PublishedArtifact = &published
	if err := s.jobs.Save(job); err != nil {
		fmt.Fprintf(log, "could not persist successful job state: %s\n", secure.Redact(err.Error(), secrets...))
		s.fail(&job, publishtarget.ErrorInternal, "could not persist the successful publish job", secrets, log)
		return
	}
}

func (s *Service) fail(
	job *publishtarget.Job,
	code string,
	message string,
	secrets []string,
	log io.Writer,
) {
	now := s.now().UTC()
	job.State = publishtarget.StateFailed
	job.Stage = publishtarget.StageFinished
	job.FinishedAt = &now
	job.Error = &publishtarget.JobError{
		Code:    code,
		Message: secure.Redact(message, secrets...),
	}
	if log != nil {
		fmt.Fprintf(log, "publish failed code=%s message=%s\n", code, job.Error.Message)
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

func environmentNames(
	plugin publishtarget.Plugin,
	settings []byte,
) ([]string, error) {
	provider, ok := plugin.(publishtarget.EnvironmentProvider)
	if !ok {
		return nil, nil
	}
	return provider.EnvironmentNames(settings)
}

func pluginSecrets(
	plugin publishtarget.Plugin,
	settings []byte,
	env []string,
) []string {
	provider, ok := plugin.(publishtarget.SecretProvider)
	if !ok {
		return nil
	}
	return provider.SecretEnvironmentValues(settings, env)
}

func failure(err error, fallbackCode string, secrets []string) (string, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fallbackCode, "publish timed out"
	case errors.Is(err, context.Canceled):
		return fallbackCode, "publish was canceled"
	}
	var coded publishtarget.CodedError
	if errors.As(err, &coded) {
		code := coded.ErrorCode()
		switch code {
		case publishtarget.ErrorPrerequisiteMissing,
			publishtarget.ErrorPublishFailed,
			publishtarget.ErrorSourceArtifactInvalid:
		default:
			code = fallbackCode
		}
		message := coded.Error()
		if message == "" {
			message = "publish failed"
		}
		return code, secure.Redact(message, secrets...)
	}
	return fallbackCode, secure.Redact(err.Error(), secrets...)
}

func invalidArgument(message string) error {
	return &publishtarget.PublishError{
		Code:    publishtarget.ErrorInvalidArgument,
		Message: message,
	}
}

func validateListRequest(request publishtarget.ListRequest) (int, map[publishtarget.State]struct{}, error) {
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
	states := make(map[publishtarget.State]struct{}, len(request.States))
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

func newJobID() (string, error) {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "publish-" + hex.EncodeToString(random[:]), nil
}

func startInputDigest(input publishtarget.StartInput) (string, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
