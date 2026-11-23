package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xt-line/polyforge-kit/build-service/internal/artifact"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/jobstore"
)

type controlledSource struct {
	started chan struct{}
	release chan struct{}
}

func (s *controlledSource) Fetch(ctx context.Context, _ buildtarget.SourceConfig, _ string, _ string, log io.Writer) (string, error) {
	s.started <- struct{}{}
	select {
	case <-s.release:
		return strings.Repeat("a", 40), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type successfulPlugin struct {
	envMu sync.Mutex
	env   []string
}

func (p *successfulPlugin) ID() string {
	return "test.plugin"
}

func (p *successfulPlugin) Validate(json.RawMessage) error {
	return nil
}

func (p *successfulPlugin) Build(_ context.Context, req buildtarget.BuildRequest) (buildtarget.ArtifactCandidate, error) {
	p.envMu.Lock()
	p.env = append([]string(nil), req.Env...)
	p.envMu.Unlock()
	path := filepath.Join(req.Workspace, "artifact.zip")
	if err := os.WriteFile(path, []byte("artifact"), 0o600); err != nil {
		return buildtarget.ArtifactCandidate{}, err
	}
	return buildtarget.ArtifactCandidate{Path: path, FileName: "artifact.zip"}, nil
}

func (p *successfulPlugin) capturedEnv() []string {
	p.envMu.Lock()
	defer p.envMu.Unlock()
	return append([]string(nil), p.env...)
}

type staticPluginResolver struct {
	plugin buildtarget.Plugin
}

func (r staticPluginResolver) Resolve(id string) (buildtarget.Plugin, error) {
	if id != r.plugin.ID() {
		return nil, buildtarget.ErrPluginNotFound
	}
	return r.plugin, nil
}

type fakeArtifactStore struct{}

func (fakeArtifactStore) Put(_ context.Context, _ string, candidate buildtarget.ArtifactCandidate) (buildtarget.Artifact, error) {
	return buildtarget.Artifact{
		Name:        candidate.FileName,
		Path:        candidate.Path,
		SizeBytes:   8,
		SHA256:      strings.Repeat("0", 64),
		ContentType: candidate.ContentType,
	}, nil
}

func (fakeArtifactStore) Resolve(string, buildtarget.Artifact) error {
	return nil
}

func TestSingleConcurrencyAndArtifactNotReady(t *testing.T) {
	source := &controlledSource{started: make(chan struct{}, 1), release: make(chan struct{})}
	service := newTestService(t, source, &successfulPlugin{}, t.TempDir())

	first, err := service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop"})
	if err != nil {
		t.Fatalf("Start(first): %v", err)
	}
	<-source.started

	_, err = service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop"})
	var coded buildtarget.CodedError
	if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorBuildBusy {
		t.Fatalf("Start(second) error = %v, want build_busy", err)
	}
	if !strings.Contains(err.Error(), first.JobID) {
		t.Fatalf("build_busy error does not include active job: %v", err)
	}
	var buildErr *buildtarget.BuildError
	if !errors.As(err, &buildErr) || buildErr.ActiveJobID != first.JobID {
		t.Fatalf("build_busy active_job_id = %+v", buildErr)
	}
	if _, err := service.Artifact(context.Background(), first.JobID); !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorArtifactNotReady {
		t.Fatalf("Artifact(running) error = %v, want artifact_not_ready", err)
	}

	close(source.release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != buildtarget.StateSucceeded || status.ResolvedCommit != strings.Repeat("a", 40) {
		t.Fatalf("finished job = %+v", status)
	}
	if status.Artifact == nil || status.Artifact.ProducerService != "build-service" || status.Artifact.ProducerJobID != first.JobID {
		t.Fatalf("artifact producer identity = %+v", status.Artifact)
	}
}

func TestStartRequestIDIsIdempotentAndRecoverable(t *testing.T) {
	dataDir := t.TempDir()
	source := &controlledSource{started: make(chan struct{}, 1), release: make(chan struct{})}
	plugin := &successfulPlugin{}
	service := newTestService(t, source, plugin, dataDir)
	request := buildtarget.StartRequest{TargetID: "desktop", RequestID: stringPointer("pipeline-run-7:build")}
	for _, invalid := range []string{"", "bad request"} {
		_, err := service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop", RequestID: stringPointer(invalid)})
		var coded buildtarget.CodedError
		if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
			t.Fatalf("request_id %q error = %v", invalid, err)
		}
	}

	first, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	<-source.started
	retry, err := service.Start(context.Background(), request)
	if err != nil || retry.JobID != first.JobID {
		t.Fatalf("retry = %+v, err = %v", retry, err)
	}
	conflict := request
	conflict.Ref = "release"
	if _, err := service.Start(context.Background(), conflict); err == nil {
		t.Fatal("conflicting request_id succeeded")
	} else {
		var coded buildtarget.CodedError
		if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorIdempotencyConflict {
			t.Fatalf("conflict error = %v", err)
		}
	}
	if _, err := service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop"}); err == nil {
		t.Fatal("non-idempotent start bypassed busy slot")
	}
	close(source.release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, err := service.Status(context.Background(), first.JobID)
	if err != nil || stored.Input == nil || stored.Input.Ref != "main" || stored.RequestDigest == "" {
		t.Fatalf("stored job = %+v, err = %v", stored, err)
	}

	reopenedJobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := NewService(
		[]buildtarget.Target{testTarget("desktop", plugin.ID())}, reopenedJobs, immediateSource{},
		staticPluginResolver{plugin: plugin}, service.artifacts,
		Options{BuildTimeout: time.Minute, NewJobID: sequentialJobIDs()},
	)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := restarted.Start(context.Background(), request)
	if err != nil || recovered.JobID != first.JobID {
		t.Fatalf("recovered retry = %+v, err = %v", recovered, err)
	}
}

func TestConcurrentDuplicateRequestIDCreatesOneBuild(t *testing.T) {
	source := &controlledSource{started: make(chan struct{}, 1), release: make(chan struct{})}
	service := newTestService(t, source, &successfulPlugin{}, t.TempDir())
	request := buildtarget.StartRequest{TargetID: "desktop", RequestID: stringPointer("pipeline-concurrent:build")}

	const callers = 8
	results := make(chan buildtarget.Job, callers)
	errorsFound := make(chan error, callers)
	var group sync.WaitGroup
	for i := 0; i < callers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			job, err := service.Start(context.Background(), request)
			if err != nil {
				errorsFound <- err
				return
			}
			results <- job
		}()
	}
	group.Wait()
	close(results)
	close(errorsFound)
	for err := range errorsFound {
		t.Fatalf("concurrent start: %v", err)
	}
	jobID := ""
	for job := range results {
		if jobID == "" {
			jobID = job.JobID
		}
		if job.JobID != jobID {
			t.Fatalf("duplicate request created %q and %q", jobID, job.JobID)
		}
	}
	snapshot, err := service.jobs.List()
	if err != nil || len(snapshot.Items) != 1 {
		t.Fatalf("jobs after concurrent starts = %+v, err = %v", snapshot, err)
	}
	close(source.release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestListFiltersOrdersLimitsAndKeepsIssues(t *testing.T) {
	dataDir := t.TempDir()
	service := newTestService(t, immediateSource{}, &successfulPlugin{}, dataDir)
	store := service.jobs.(*jobstore.Store)
	base := time.Date(2026, 11, 8, 3, 0, 0, 0, time.UTC)
	jobs := []buildtarget.Job{
		{
			Version: 1, JobID: "job-list-a", TargetID: "desktop", PluginID: "test.plugin",
			RequestedRef: "main", ResolvedCommit: strings.Repeat("a", 40), State: buildtarget.StateFailed,
			Stage: buildtarget.StageFinished, CreatedAt: base, UpdatedAt: base.Add(time.Minute),
		},
		{
			Version: 1, JobID: "job-list-c", TargetID: "desktop", PluginID: "test.plugin",
			RequestedRef: "main", State: buildtarget.StateRunning, Stage: buildtarget.StageBuilding,
			CreatedAt: base, UpdatedAt: base.Add(2 * time.Minute),
		},
		{
			Version: 1, JobID: "job-list-b", TargetID: "other", PluginID: "test.plugin",
			RequestedRef: "main", State: buildtarget.StateFailed, Stage: buildtarget.StageFinished,
			CreatedAt: base, UpdatedAt: base.Add(time.Minute),
		},
	}
	for _, job := range jobs {
		if err := store.Create(job); err != nil {
			t.Fatal(err)
		}
	}
	corruptDir := filepath.Join(store.Root(), "job-list-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "job.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := service.List(context.Background(), buildtarget.ListRequest{
		States: []buildtarget.State{buildtarget.StateRunning, buildtarget.StateFailed},
		Limit:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 || !result.HasMore {
		t.Fatalf("list result = %+v", result)
	}
	if result.Items[0].Job.JobID != "job-list-c" || result.Items[1].Job.JobID != "job-list-b" {
		t.Fatalf("ordered items = %+v", result.Items)
	}
	if len(result.Issues) != 1 || result.Issues[0].JobID != "job-list-corrupt" {
		t.Fatalf("issues = %+v", result.Issues)
	}

	filtered, err := service.List(context.Background(), buildtarget.ListRequest{
		States:   []buildtarget.State{buildtarget.StateFailed},
		TargetID: "desktop",
		Limit:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].Job.JobID != "job-list-a" || filtered.HasMore {
		t.Fatalf("filtered result = %+v", filtered)
	}
	if len(filtered.Issues) != 1 {
		t.Fatalf("filters hid issues: %+v", filtered.Issues)
	}
}

func TestListRejectsInvalidRequests(t *testing.T) {
	service := newTestService(t, immediateSource{}, &successfulPlugin{}, t.TempDir())
	for _, request := range []buildtarget.ListRequest{
		{States: []buildtarget.State{}},
		{States: []buildtarget.State{buildtarget.StateFailed, buildtarget.StateFailed}},
		{States: []buildtarget.State{"unknown"}},
		{Limit: -1},
		{Limit: 101},
		{TargetID: " desktop "},
	} {
		_, err := service.List(context.Background(), request)
		var coded buildtarget.CodedError
		if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
			t.Fatalf("List(%+v) error = %v", request, err)
		}
	}
}

func TestLogMapsStableErrors(t *testing.T) {
	service := newTestService(t, immediateSource{}, &successfulPlugin{}, t.TempDir())
	for _, test := range []struct {
		jobID string
		after int64
		code  string
	}{
		{"job-missing", 0, buildtarget.ErrorJobNotFound},
		{"../bad", 0, buildtarget.ErrorInvalidArgument},
	} {
		_, err := service.Log(context.Background(), test.jobID, test.after, 1)
		var coded buildtarget.CodedError
		if !errors.As(err, &coded) || coded.ErrorCode() != test.code {
			t.Fatalf("Log(%q) error = %v, want %s", test.jobID, err, test.code)
		}
	}
	store := service.jobs.(*jobstore.Store)
	job := buildtarget.Job{
		Version: 1, JobID: "job-log-map", TargetID: "desktop", PluginID: "test.plugin",
		RequestedRef: "main", State: buildtarget.StateRunning, Stage: buildtarget.StageFetching, CreatedAt: time.Now(),
	}
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	_, err := service.Log(context.Background(), job.JobID, 0, 1)
	var coded buildtarget.CodedError
	if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorLogNotReady {
		t.Fatalf("missing log error = %v", err)
	}
	logPath, _ := store.LogPath(job.JobID)
	if err := os.WriteFile(logPath, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = service.Log(context.Background(), job.JobID, 3, 1)
	if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidLogOffset {
		t.Fatalf("bad offset error = %v", err)
	}
}

func TestPluginReceivesEnvironmentWithoutSourceCredentials(t *testing.T) {
	const tokenEnv = "POLYFORGE_BUILD_TEST_TOKEN"
	t.Setenv(tokenEnv, "token-sentinel-plugin-boundary")
	t.Setenv("BUILD_GIT_AUTH_HEADER", "Authorization: Basic should-not-reach-plugin")

	plugin := &successfulPlugin{}
	service := newTestService(t, immediateSource{}, plugin, t.TempDir())
	targets, err := service.targetsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	targets[0].Source.TokenEnv = tokenEnv
	service = newServiceWithTargets(t, targets, immediateSource{}, plugin, t.TempDir())

	job, err := service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil || status.State != buildtarget.StateSucceeded {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	env := strings.Join(plugin.capturedEnv(), "\n")
	if strings.Contains(env, tokenEnv+"=") || strings.Contains(env, "BUILD_GIT_AUTH_HEADER=") {
		t.Fatalf("plugin environment retained source credentials")
	}
}

type immediateSource struct{}

func (immediateSource) Fetch(context.Context, buildtarget.SourceConfig, string, string, io.Writer) (string, error) {
	return strings.Repeat("b", 40), nil
}

type leakingFailureSource struct {
	message string
}

func (s leakingFailureSource) Fetch(_ context.Context, _ buildtarget.SourceConfig, _ string, _ string, log io.Writer) (string, error) {
	fmt.Fprintf(log, "git output token=%s\n", s.message)
	return "", &buildtarget.BuildError{
		Code:    buildtarget.ErrorBuildFailed,
		Message: "git failed with token=" + s.message,
		Cause:   errors.New("token=" + s.message),
	}
}

// TestProperty5TokenSentinelNeverPersistedOrReturned checks every durable and
// API-visible path available to a source failure.
func TestProperty5TokenSentinelNeverPersistedOrReturned(t *testing.T) {
	const tokenEnv = "POLYFORGE_BUILD_SENTINEL_TOKEN"
	const token = "token-sentinel-persisted-83b5c2"
	t.Setenv(tokenEnv, token)

	dataDir := t.TempDir()
	target := testTarget("desktop", "test.plugin")
	target.Source.TokenEnv = tokenEnv
	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := artifact.NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(
		[]buildtarget.Target{target},
		jobs,
		leakingFailureSource{message: token},
		staticPluginResolver{plugin: &successfulPlugin{}},
		artifacts,
		Options{BuildTimeout: time.Minute, NewJobID: sequentialJobIDs()},
	)
	if err != nil {
		t.Fatal(err)
	}
	job, err := service.Start(context.Background(), buildtarget.StartRequest{TargetID: "desktop"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != buildtarget.StateFailed || status.Error == nil {
		t.Fatalf("failed status = %+v", status)
	}
	if strings.Contains(status.Error.Message, token) {
		t.Fatalf("job error returned token: %q", status.Error.Message)
	}

	jobPath := filepath.Join(dataDir, "jobs", job.JobID, "job.json")
	jobJSON, err := os.ReadFile(jobPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jobJSON), token) {
		t.Fatalf("job JSON contains token: %s", jobJSON)
	}
	logPath := filepath.Join(dataDir, "jobs", job.JobID, "build.log")
	buildLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(buildLog), token) {
		t.Fatalf("build log contains token: %s", buildLog)
	}
	if !strings.Contains(string(buildLog), "[REDACTED]") {
		t.Fatalf("build log does not show redaction evidence: %s", buildLog)
	}
}

func newTestService(t *testing.T, source SourceFetcher, plugin buildtarget.Plugin, dataDir string) *Service {
	t.Helper()
	return newServiceWithTargets(t, []buildtarget.Target{testTarget("desktop", plugin.ID())}, source, plugin, dataDir)
}

func newServiceWithTargets(t *testing.T, targets []buildtarget.Target, source SourceFetcher, plugin buildtarget.Plugin, dataDir string) *Service {
	t.Helper()
	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := artifact.NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(
		targets,
		jobs,
		source,
		staticPluginResolver{plugin: plugin},
		artifacts,
		Options{BuildTimeout: time.Minute, NewJobID: sequentialJobIDs()},
	)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func testTarget(id, plugin string) buildtarget.Target {
	return buildtarget.Target{
		ID:       id,
		Plugin:   plugin,
		Source:   buildtarget.SourceConfig{Kind: "git", URL: "https://example.invalid/repo.git", Ref: "main"},
		Settings: json.RawMessage(`{}`),
	}
}

func sequentialJobIDs() func() (string, error) {
	var mu sync.Mutex
	next := 0
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		next++
		return fmt.Sprintf("job-test-%d", next), nil
	}
}

func stringPointer(value string) *string {
	return &value
}

func (s *Service) targetsSnapshot() ([]buildtarget.Target, error) {
	if s == nil {
		return nil, errors.New("nil service")
	}
	targets := make([]buildtarget.Target, 0, len(s.targets))
	for _, target := range s.targets {
		targets = append(targets, target)
	}
	return targets, nil
}
