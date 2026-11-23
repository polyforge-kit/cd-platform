package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/artifact"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/jobstore"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/sourceartifact"
)

type testPlugin struct {
	id      string
	publish func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error)
}

func (p testPlugin) ID() string { return p.id }

func (testPlugin) Validate(json.RawMessage) error { return nil }

func (p testPlugin) Publish(
	ctx context.Context,
	request publishtarget.PublishRequest,
) (publishtarget.ArtifactCandidate, error) {
	return p.publish(ctx, request)
}

type failingArtifactStore struct{}

func (failingArtifactStore) Put(
	context.Context,
	string,
	publishtarget.ArtifactCandidate,
) (publishtarget.PublishedArtifact, error) {
	return publishtarget.PublishedArtifact{}, errors.New("store unavailable")
}

func (failingArtifactStore) Resolve(string, publishtarget.PublishedArtifact) error {
	return nil
}

func TestSingleConcurrencySuccessAndArtifactNotReady(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			startedOnce.Do(func() { close(started) })
			<-release
			return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	request := validStartRequest(sourcePath, sourceSHA)

	first, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatalf("Start(first): %v", err)
	}
	<-started

	_, err = service.Start(context.Background(), request)
	requireCode(t, err, publishtarget.ErrorPublishBusy, first.JobID)

	_, err = service.Artifact(context.Background(), first.JobID)
	requireCode(t, err, publishtarget.ErrorArtifactNotReady)

	close(release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != publishtarget.StateSucceeded ||
		status.Stage != publishtarget.StageFinished ||
		status.SourceArtifact == nil ||
		status.PublishedArtifact == nil ||
		status.FinishedAt == nil {
		t.Fatalf("finished job = %+v", status)
	}
	if status.SourceArtifact.SHA256 != sourceSHA {
		t.Fatalf("source SHA-256 = %s, want %s", status.SourceArtifact.SHA256, sourceSHA)
	}
	published, err := service.Artifact(context.Background(), first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if published.Name != "Sample-1.0.0-macos.zip" ||
		published.Version != "1.0.0" ||
		published.ProducerService != "publish-service" ||
		published.ProducerJobID != first.JobID ||
		published.SHA256 == "" ||
		published.SizeBytes <= 0 {
		t.Fatalf("published artifact = %+v", published)
	}

	second, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatalf("Start(second after terminal): %v", err)
	}
	if second.JobID == first.JobID {
		t.Fatalf("second job reused terminal job ID %q", second.JobID)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestStartRequestIDIsIdempotentAndRecoverable(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			once.Do(func() { close(started) })
			<-release
			return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	request := validStartRequest(sourcePath, sourceSHA)
	request.RequestID = stringPointer("pipeline-run-7:publish")

	first, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	retry, err := service.Start(context.Background(), request)
	if err != nil || retry.JobID != first.JobID {
		t.Fatalf("retry = %+v, err = %v", retry, err)
	}
	conflict := request
	conflict.ReleaseVersion = "1.0.1"
	if _, err := service.Start(context.Background(), conflict); err == nil {
		t.Fatal("conflicting request_id succeeded")
	} else {
		requireCode(t, err, publishtarget.ErrorIdempotencyConflict)
	}
	busyRequest := request
	busyRequest.RequestID = nil
	_, err = service.Start(context.Background(), busyRequest)
	requireCode(t, err, publishtarget.ErrorPublishBusy, first.JobID)
	var publishErr *publishtarget.PublishError
	if !errors.As(err, &publishErr) || publishErr.ActiveJobID != first.JobID {
		t.Fatalf("publish_busy active_job_id = %+v", publishErr)
	}

	close(release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, err := service.Status(context.Background(), first.JobID)
	if err != nil || stored.Input == nil || stored.Input.ArtifactPath != sourcePath || stored.RequestDigest == "" {
		t.Fatalf("stored job = %+v, err = %v", stored, err)
	}
	reopenedJobs, err := jobstore.New(service.jobs.(*jobstore.Store).Root())
	if err != nil {
		t.Fatal(err)
	}
	targets := []publishtarget.Target{{ID: "desktop", Plugin: plugin.ID(), Settings: json.RawMessage(`{}`)}}
	restarted, err := New(targets, reopenedJobs, service.source, service.plugins, service.artifacts, Options{
		PublishTimeout: time.Minute, NewJobID: sequentialPublishIDs(), Environment: service.environment,
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := restarted.Start(context.Background(), request)
	if err != nil || recovered.JobID != first.JobID {
		t.Fatalf("recovered retry = %+v, err = %v", recovered, err)
	}
}

func TestConcurrentDuplicateRequestIDCreatesOnePublish(t *testing.T) {
	release := make(chan struct{})
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			<-release
			return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	request := validStartRequest(sourcePath, sourceSHA)
	request.RequestID = stringPointer("pipeline-concurrent:publish")

	const callers = 8
	results := make(chan publishtarget.Job, callers)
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
	close(release)
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestListFiltersOrdersLimitsAndKeepsIssues(t *testing.T) {
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			return publishtarget.ArtifactCandidate{}, nil
		},
	}
	service, _, _ := newTestService(t, plugin, nil)
	store := service.jobs.(*jobstore.Store)
	base := time.Date(2026, 11, 8, 4, 0, 0, 0, time.UTC)
	jobs := []publishtarget.Job{
		{
			Version: 1, JobID: "publish-list-a", TargetID: "mac", PluginID: "test-plugin",
			ReleaseVersion: "1.0.0", State: publishtarget.StateFailed, Stage: publishtarget.StageFinished,
			CreatedAt: base, UpdatedAt: base.Add(time.Minute),
		},
		{
			Version: 1, JobID: "publish-list-c", TargetID: "mac", PluginID: "test-plugin",
			ReleaseVersion: "1.0.1", State: publishtarget.StateRunning, Stage: publishtarget.StagePublishing,
			CreatedAt: base, UpdatedAt: base.Add(2 * time.Minute),
		},
		{
			Version: 1, JobID: "publish-list-b", TargetID: "other", PluginID: "test-plugin",
			ReleaseVersion: "1.0.2", State: publishtarget.StateFailed, Stage: publishtarget.StageFinished,
			CreatedAt: base, UpdatedAt: base.Add(time.Minute),
		},
	}
	for _, job := range jobs {
		if err := store.Create(job); err != nil {
			t.Fatal(err)
		}
	}
	corruptDir := filepath.Join(store.Root(), "publish-list-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "job.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := service.List(context.Background(), publishtarget.ListRequest{
		States: []publishtarget.State{publishtarget.StateRunning, publishtarget.StateFailed},
		Limit:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 || !result.HasMore || result.Items[0].Job.JobID != "publish-list-c" || result.Items[1].Job.JobID != "publish-list-b" {
		t.Fatalf("list result = %+v", result)
	}
	if len(result.Issues) != 1 || result.Issues[0].JobID != "publish-list-corrupt" {
		t.Fatalf("issues = %+v", result.Issues)
	}

	filtered, err := service.List(context.Background(), publishtarget.ListRequest{
		States:   []publishtarget.State{publishtarget.StateFailed},
		TargetID: "mac",
		Limit:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].Job.JobID != "publish-list-a" || len(filtered.Issues) != 1 {
		t.Fatalf("filtered result = %+v", filtered)
	}
}

func TestListRejectsInvalidRequests(t *testing.T) {
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			return publishtarget.ArtifactCandidate{}, nil
		},
	}
	service, _, _ := newTestService(t, plugin, nil)
	for _, request := range []publishtarget.ListRequest{
		{States: []publishtarget.State{}},
		{States: []publishtarget.State{publishtarget.StateFailed, publishtarget.StateFailed}},
		{States: []publishtarget.State{"unknown"}},
		{Limit: -1},
		{Limit: 101},
		{TargetID: " mac "},
	} {
		_, err := service.List(context.Background(), request)
		requireCode(t, err, publishtarget.ErrorInvalidArgument)
	}
}

func TestLogMapsStableErrors(t *testing.T) {
	plugin := testPlugin{id: "test-plugin", publish: func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
		return publishtarget.ArtifactCandidate{}, nil
	}}
	service, _, _ := newTestService(t, plugin, nil)
	for _, test := range []struct {
		jobID string
		code  string
	}{
		{"publish-missing", publishtarget.ErrorJobNotFound},
		{"../bad", publishtarget.ErrorInvalidArgument},
	} {
		_, err := service.Log(context.Background(), test.jobID, 0, 1)
		requireCode(t, err, test.code)
	}
	store := service.jobs.(*jobstore.Store)
	job := publishtarget.Job{
		Version: 1, JobID: "publish-log-map", TargetID: "desktop", PluginID: "test-plugin",
		ReleaseVersion: "1.0.0", State: publishtarget.StateRunning,
		Stage: publishtarget.StageVerifyingArtifact, CreatedAt: time.Now(),
	}
	if err := store.Create(job); err != nil {
		t.Fatal(err)
	}
	_, err := service.Log(context.Background(), job.JobID, 0, 1)
	requireCode(t, err, publishtarget.ErrorLogNotReady)
	logPath, _ := store.LogPath(job.JobID)
	if err := os.WriteFile(logPath, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = service.Log(context.Background(), job.JobID, 3, 1)
	requireCode(t, err, publishtarget.ErrorInvalidLogOffset)
}

func TestSourceValidationFailureDoesNotInvokePlugin(t *testing.T) {
	var calls atomic.Int32
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			calls.Add(1)
			return publishtarget.ArtifactCandidate{}, nil
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	request := validStartRequest(sourcePath, sourceSHA)
	request.ArtifactSHA256 = strings.Repeat("0", 64)

	job, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != publishtarget.StateFailed ||
		status.Error == nil ||
		status.Error.Code != publishtarget.ErrorSourceArtifactInvalid {
		t.Fatalf("failed status = %+v", status)
	}
	if calls.Load() != 0 {
		t.Fatalf("plugin was called %d times after source validation failed", calls.Load())
	}
}

func TestPluginFailureReleasesActiveSlot(t *testing.T) {
	var calls atomic.Int32
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			if calls.Add(1) == 1 {
				return publishtarget.ArtifactCandidate{}, &publishtarget.PublishError{
					Code:    publishtarget.ErrorPublishFailed,
					Message: "signing failed",
				}
			}
			return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	request := validStartRequest(sourcePath, sourceSHA)

	first, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	failed, err := service.Status(context.Background(), first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != publishtarget.StateFailed ||
		failed.Error == nil ||
		failed.Error.Code != publishtarget.ErrorPublishFailed {
		t.Fatalf("failed job = %+v", failed)
	}

	second, err := service.Start(context.Background(), request)
	if err != nil {
		t.Fatalf("start after plugin failure: %v", err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	succeeded, err := service.Status(context.Background(), second.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if succeeded.State != publishtarget.StateSucceeded {
		t.Fatalf("second job = %+v", succeeded)
	}
}

func TestArtifactStoreFailureFailsJob(t *testing.T) {
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, failingArtifactStore{})
	job, err := service.Start(context.Background(), validStartRequest(sourcePath, sourceSHA))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != publishtarget.StateFailed ||
		status.Error == nil ||
		status.Error.Code != publishtarget.ErrorPublishFailed {
		t.Fatalf("failed job = %+v", status)
	}
}

func TestPublishTimeoutFailsJob(t *testing.T) {
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(ctx context.Context, _ publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			<-ctx.Done()
			return publishtarget.ArtifactCandidate{}, ctx.Err()
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)
	service.timeout = 25 * time.Millisecond
	job, err := service.Start(context.Background(), validStartRequest(sourcePath, sourceSHA))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != publishtarget.StateFailed ||
		status.Error == nil ||
		status.Error.Code != publishtarget.ErrorPublishFailed ||
		!strings.Contains(status.Error.Message, "timed out") {
		t.Fatalf("timeout status = %+v", status)
	}
}

func TestStartAndStatusValidation(t *testing.T) {
	plugin := testPlugin{
		id: "test-plugin",
		publish: func(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
			return publishtarget.ArtifactCandidate{}, nil
		},
	}
	service, sourcePath, sourceSHA := newTestService(t, plugin, nil)

	tests := []struct {
		name   string
		change func(*publishtarget.StartRequest)
		code   string
	}{
		{"unknown target", func(request *publishtarget.StartRequest) { request.TargetID = "missing" }, publishtarget.ErrorInvalidTarget},
		{"bad version", func(request *publishtarget.StartRequest) { request.ReleaseVersion = "../bad" }, publishtarget.ErrorInvalidArgument},
		{"bad sha", func(request *publishtarget.StartRequest) { request.ArtifactSHA256 = "ABC" }, publishtarget.ErrorInvalidArgument},
		{"relative artifact", func(request *publishtarget.StartRequest) { request.ArtifactPath = "relative.zip" }, publishtarget.ErrorInvalidArgument},
		{"bad request id", func(request *publishtarget.StartRequest) { request.RequestID = stringPointer("bad request") }, publishtarget.ErrorInvalidArgument},
		{"empty request id", func(request *publishtarget.StartRequest) { request.RequestID = stringPointer("") }, publishtarget.ErrorInvalidArgument},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := validStartRequest(sourcePath, sourceSHA)
			test.change(&request)
			_, err := service.Start(context.Background(), request)
			requireCode(t, err, test.code)
		})
	}

	_, err := service.Status(context.Background(), "../bad")
	requireCode(t, err, publishtarget.ErrorInvalidArgument)
	_, err = service.Status(context.Background(), "publish-missing")
	requireCode(t, err, publishtarget.ErrorJobNotFound)
}

func TestPluginReceivesMinimalEnvironmentAndSecretProvider(t *testing.T) {
	const safeName = "PUBLISH_SIGNING_REFERENCE"
	const secretName = "APPLE_API_KEY_SENTINEL"
	const secret = "publish-secret-sentinel"
	var captured []string
	var mu sync.Mutex

	plugin := secretEnvironmentPlugin{
		testPlugin: testPlugin{
			id: "test-plugin",
			publish: func(_ context.Context, request publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
				mu.Lock()
				captured = append([]string(nil), request.Env...)
				mu.Unlock()
				fmt.Fprintf(request.Log, "tool output contains %s\n", secret)
				return writeCandidate(request.Workspace, "Sample-1.0.0-macos.zip")
			},
		},
		environmentNames: []string{safeName},
		secrets:          []string{secret},
	}
	service, sourcePath, sourceSHA := newTestServiceWithEnvironment(
		t,
		plugin,
		nil,
		[]string{
			"HOME=/Users/test",
			"PATH=/usr/bin:/bin",
			safeName + "=profile-reference",
			secretName + "=" + secret,
		},
	)
	job, err := service.Start(context.Background(), validStartRequest(sourcePath, sourceSHA))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, err := service.Status(context.Background(), job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != publishtarget.StateSucceeded {
		t.Fatalf("job = %+v", status)
	}

	mu.Lock()
	env := strings.Join(captured, "\n")
	mu.Unlock()
	if !strings.Contains(env, safeName+"=profile-reference") {
		t.Fatalf("plugin environment is missing declared reference: %s", env)
	}
	if strings.Contains(env, secretName+"=") || strings.Contains(env, secret) {
		t.Fatalf("plugin environment retained secret: %s", env)
	}

	logPath := filepath.Join(service.jobs.(*jobstore.Store).Root(), job.JobID, "publish.log")
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), secret) {
		t.Fatalf("publish log contains secret: %s", logData)
	}
	if !strings.Contains(string(logData), "[REDACTED]") {
		t.Fatalf("publish log has no redaction evidence: %s", logData)
	}
}

type secretEnvironmentPlugin struct {
	testPlugin
	environmentNames []string
	secrets          []string
}

func (p secretEnvironmentPlugin) EnvironmentNames(json.RawMessage) ([]string, error) {
	return append([]string(nil), p.environmentNames...), nil
}

func (p secretEnvironmentPlugin) SecretEnvironmentValues(json.RawMessage, []string) []string {
	return append([]string(nil), p.secrets...)
}

func newTestService(
	t *testing.T,
	plugin publishtarget.Plugin,
	artifactStore ArtifactStore,
) (*Service, string, string) {
	t.Helper()
	return newTestServiceWithEnvironment(t, plugin, artifactStore, []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"})
}

func newTestServiceWithEnvironment(
	t *testing.T,
	plugin publishtarget.Plugin,
	artifactStore ArtifactStore,
	environment []string,
) (*Service, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	sourceRoot := filepath.Join(dataDir, "build-artifacts")
	if err := os.MkdirAll(sourceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(sourceRoot, "Sample-macos.zip")
	sourceBytes := []byte("source-app-zip")
	if err := os.WriteFile(sourcePath, sourceBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sourceSHA := sha256Hex(sourceBytes)

	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := sourceartifact.New([]string{sourceRoot})
	if err != nil {
		t.Fatal(err)
	}
	if artifactStore == nil {
		artifactStore, err = artifact.NewLocalStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
	}
	registry := publishtarget.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	ids := sequentialPublishIDs()
	service, err := New(
		[]publishtarget.Target{{
			ID:       "desktop",
			Plugin:   plugin.ID(),
			Settings: json.RawMessage(`{}`),
		}},
		jobs,
		source,
		registry,
		artifactStore,
		Options{
			PublishTimeout: time.Minute,
			NewJobID:       ids,
			Environment:    func() []string { return append([]string(nil), environment...) },
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return service, sourcePath, sourceSHA
}

func validStartRequest(path, sha string) publishtarget.StartRequest {
	return publishtarget.StartRequest{
		TargetID:       "desktop",
		ArtifactPath:   path,
		ArtifactSHA256: sha,
		ReleaseVersion: "1.0.0",
	}
}

func writeCandidate(workspace, name string) (publishtarget.ArtifactCandidate, error) {
	path := filepath.Join(workspace, "dist", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return publishtarget.ArtifactCandidate{}, err
	}
	if err := os.WriteFile(path, []byte("published-artifact"), 0o600); err != nil {
		return publishtarget.ArtifactCandidate{}, err
	}
	return publishtarget.ArtifactCandidate{
		Path:        path,
		FileName:    name,
		ContentType: "application/zip",
	}, nil
}

func sequentialPublishIDs() func() (string, error) {
	var mu sync.Mutex
	next := 0
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		next++
		return fmt.Sprintf("publish-test-%d", next), nil
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func stringPointer(value string) *string {
	return &value
}

func requireCode(t *testing.T, err error, code string, substrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s", code)
	}
	var coded publishtarget.CodedError
	if !errors.As(err, &coded) || coded.ErrorCode() != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	for _, substring := range substrings {
		if !strings.Contains(err.Error(), substring) {
			t.Fatalf("error %q does not contain %q", err, substring)
		}
	}
}
