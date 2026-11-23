package integration_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/artifact"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/jobstore"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/mcpfacade"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/plugins/macosdeveloper"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publish"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/sourceartifact"
)

const (
	targetID          = "macos-developer-id"
	appBundleName     = "PolyforgeSample.app"
	fixtureExecutable = "PolyforgeSample"
	releaseVersion    = "1.2.3"
	testIdentity      = "Developer ID Application: Polyforge Test"
	testProfile       = "polyforge-notary-test"
)

var validSettings = json.RawMessage(`{
	"input_format": "app_zip",
	"distribution_format": "zip",
	"output_dir": "dist",
	"signing_identity_env": "PUBLISH_CODESIGN_IDENTITY",
	"notary_profile_env": "PUBLISH_NOTARY_KEYCHAIN_PROFILE"
}`)

type startResult struct {
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type artifactResult struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
	Version     string `json:"version"`
}

type jobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type statusResult struct {
	JobID             string                           `json:"job_id"`
	TargetID          string                           `json:"target_id"`
	PluginID          string                           `json:"plugin_id"`
	ReleaseVersion    string                           `json:"release_version"`
	State             string                           `json:"state"`
	Stage             string                           `json:"stage"`
	CreatedAt         time.Time                        `json:"created_at"`
	FinishedAt        *time.Time                       `json:"finished_at"`
	SourceArtifact    *publishtarget.SourceArtifact    `json:"source_artifact"`
	PublishedArtifact *publishtarget.PublishedArtifact `json:"published_artifact"`
	Error             *jobError                        `json:"error"`
}

type fakeAppleRunner struct {
	mu             sync.Mutex
	calls          []macosdeveloper.Command
	notaryOutput   string
	failNotary     bool
	secretForError string
	resolvePlist   bool

	extractionStarted chan struct{}
	releaseExtraction <-chan struct{}
	startOnce         sync.Once
}

func newFakeAppleRunner() *fakeAppleRunner {
	return &fakeAppleRunner{
		notaryOutput: `{"id":"submission-123","status":"Accepted"}`,
	}
}

func (r *fakeAppleRunner) Run(ctx context.Context, command macosdeveloper.Command) error {
	copied := command
	copied.Args = append([]string(nil), command.Args...)
	copied.Env = append([]string(nil), command.Env...)
	r.mu.Lock()
	r.calls = append(r.calls, copied)
	failNotary := r.failNotary
	notaryOutput := r.notaryOutput
	secretForError := r.secretForError
	resolvePlist := r.resolvePlist
	r.mu.Unlock()

	switch command.Name {
	case "ditto":
		switch {
		case len(command.Args) >= 4 && command.Args[0] == "-x" && command.Args[1] == "-k":
			if r.extractionStarted != nil {
				r.startOnce.Do(func() { close(r.extractionStarted) })
				if r.releaseExtraction != nil {
					select {
					case <-r.releaseExtraction:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return extractZip(
				command.Args[len(command.Args)-2],
				command.Args[len(command.Args)-1],
			)
		case len(command.Args) >= 4 && command.Args[0] == "-c" && command.Args[1] == "-k":
			source := command.Args[len(command.Args)-2]
			destination := command.Args[len(command.Args)-1]
			return zipDirectory(source, destination)
		}
	case "plutil":
		if resolvePlist {
			process := exec.CommandContext(ctx, "plutil", command.Args...)
			process.Dir = command.Dir
			process.Env = command.Env
			process.Stdout = command.Stdout
			process.Stderr = command.Stderr
			return process.Run()
		}
		_, err := fmt.Fprintln(command.Stdout, fixtureExecutable)
		return err
	case "codesign":
		if len(command.Args) > 0 && command.Args[0] == "--force" {
			appPath := command.Args[len(command.Args)-1]
			signatureDir := filepath.Join(appPath, "Contents", "_CodeSignature")
			if err := os.MkdirAll(signatureDir, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(
				filepath.Join(signatureDir, "CodeResources"),
				[]byte("fake Developer ID signature\n"),
				0o600,
			); err != nil {
				return err
			}
			if secretForError != "" {
				_, _ = fmt.Fprintf(command.Stderr, "fake codesign output %s\n", secretForError)
			}
		}
		return nil
	case "xcrun":
		if len(command.Args) == 0 {
			return fmt.Errorf("xcrun requires arguments")
		}
		if command.Args[0] == "notarytool" {
			if failNotary {
				return fmt.Errorf("fake notary failure containing %s", secretForError)
			}
			_, err := io.WriteString(command.Stdout, notaryOutput)
			return err
		}
		if command.Args[0] == "stapler" {
			return nil
		}
	case "spctl":
		return nil
	}
	return fmt.Errorf("unexpected fake command %s %v", command.Name, command.Args)
}

func (r *fakeAppleRunner) snapshot() []macosdeveloper.Command {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]macosdeveloper.Command, len(r.calls))
	for index, command := range r.calls {
		result[index] = command
		result[index].Args = append([]string(nil), command.Args...)
		result[index].Env = append([]string(nil), command.Env...)
	}
	return result
}

func (r *fakeAppleRunner) setFailure(secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failNotary = true
	r.secretForError = secret
}

type publishHarness struct {
	service    *publish.Service
	jobs       *jobstore.Store
	dataDir    string
	sourcePath string
	sourceSHA  string
}

func newPublishHarness(
	t *testing.T,
	runner macosdeveloper.CommandRunner,
	environment []string,
) publishHarness {
	t.Helper()
	return newPublishHarnessWithSource(t, runner, environment, "")
}

func newPublishHarnessWithSource(
	t *testing.T,
	runner macosdeveloper.CommandRunner,
	environment []string,
	sourcePath string,
) publishHarness {
	t.Helper()
	dataDir := t.TempDir()
	sourceRoot := filepath.Join(dataDir, "build-artifacts")
	if sourcePath == "" {
		if err := os.MkdirAll(sourceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		sourcePath = createSampleAppZip(t, sourceRoot)
	} else {
		absolute, err := filepath.Abs(sourcePath)
		if err != nil {
			t.Fatal(err)
		}
		sourcePath = absolute
		sourceRoot = filepath.Dir(sourcePath)
	}
	sourceSHA, err := fileSHA256(sourcePath)
	if err != nil {
		t.Fatal(err)
	}

	plugin := macosdeveloper.NewWithConfig(macosdeveloper.Config{
		Runner: runner,
		LookPath: func(name string) (string, error) {
			return "/fake/" + name, nil
		},
	})
	registry := publishtarget.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := sourceartifact.New([]string{sourceRoot})
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := artifact.NewLocalStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	service, err := publish.New(
		[]publishtarget.Target{{
			ID:       targetID,
			Plugin:   plugin.ID(),
			Settings: validSettings,
		}},
		jobs,
		verifier,
		registry,
		artifacts,
		publish.Options{
			PublishTimeout: time.Minute,
			Environment: func() []string {
				return append([]string(nil), environment...)
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = service.Wait(waitCtx)
	})
	return publishHarness{
		service:    service,
		jobs:       jobs,
		dataDir:    dataDir,
		sourcePath: sourcePath,
		sourceSHA:  sourceSHA,
	}
}

func TestMCPEndToEndMacOSPublishWithFakeApple(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	runner := newFakeAppleRunner()
	runner.extractionStarted = started
	runner.releaseExtraction = release
	harness := newPublishHarness(t, runner, []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"PUBLISH_CODESIGN_IDENTITY=" + testIdentity,
		"PUBLISH_NOTARY_KEYCHAIN_PROFILE=" + testProfile,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	httpServer := httptest.NewServer(mcpfacade.New(harness.service))
	defer httpServer.Close()
	session := connectMCP(t, ctx, httpServer.URL)
	defer session.Close()

	assertToolCatalog(t, ctx, session)
	requireToolError(
		t,
		toolError(t, ctx, session, "publish.start", map[string]any{
			"target_id":       "ios-app-store",
			"artifact_path":   harness.sourcePath,
			"artifact_sha256": harness.sourceSHA,
			"version":         releaseVersion,
		}),
		publishtarget.ErrorInvalidTarget,
	)
	for _, name := range []string{"publish.status", "publish.artifact"} {
		requireToolError(
			t,
			toolError(t, ctx, session, name, map[string]any{
				"job_id": "publish-does-not-exist",
			}),
			publishtarget.ErrorJobNotFound,
		)
	}

	start := callTool[startResult](t, ctx, session, "publish.start", map[string]any{
		"target_id":       targetID,
		"artifact_path":   harness.sourcePath,
		"artifact_sha256": harness.sourceSHA,
		"version":         releaseVersion,
	})
	if start.JobID == "" || start.State != string(publishtarget.StateRunning) {
		t.Fatalf("publish.start result = %+v", start)
	}

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("wait for fake Apple extraction: %v", ctx.Err())
	}
	requireToolError(
		t,
		toolError(t, ctx, session, "publish.start", map[string]any{
			"target_id":       targetID,
			"artifact_path":   harness.sourcePath,
			"artifact_sha256": harness.sourceSHA,
			"version":         releaseVersion,
		}),
		publishtarget.ErrorPublishBusy,
		start.JobID,
	)
	requireToolError(
		t,
		toolError(t, ctx, session, "publish.artifact", map[string]any{
			"job_id": start.JobID,
		}),
		publishtarget.ErrorArtifactNotReady,
	)
	close(release)

	finished := waitForTerminalJob(t, ctx, session, start.JobID)
	if finished.State != string(publishtarget.StateSucceeded) {
		t.Fatalf("publish failed: state=%s stage=%s error=%+v", finished.State, finished.Stage, finished.Error)
	}
	if finished.TargetID != targetID ||
		finished.PluginID != macosdeveloper.PluginID ||
		finished.ReleaseVersion != releaseVersion ||
		finished.SourceArtifact == nil ||
		finished.PublishedArtifact == nil ||
		finished.FinishedAt == nil {
		t.Fatalf("finished publish job = %+v", finished)
	}
	if finished.SourceArtifact.SHA256 != harness.sourceSHA {
		t.Fatalf("source SHA-256 = %s, want %s", finished.SourceArtifact.SHA256, harness.sourceSHA)
	}

	published := callTool[artifactResult](t, ctx, session, "publish.artifact", map[string]any{
		"job_id": start.JobID,
	})
	verifyPublishedArtifact(t, published, harness.dataDir)
	assertFakeAppleCommandSequence(t, runner.snapshot())

	t.Logf(
		"MCP fake-Apple E2E artifact: job=%s source_sha256=%s path=%s size=%d sha256=%s",
		start.JobID,
		harness.sourceSHA,
		published.Path,
		published.SizeBytes,
		published.SHA256,
	)
}

func TestCrossServiceBuildArtifactPublishWithFakeApple(t *testing.T) {
	if os.Getenv("PUBLISH_CROSS_SERVICE_ACCEPTANCE") != "1" {
		t.Skip("set PUBLISH_CROSS_SERVICE_ACCEPTANCE=1 and provide a build-service artifact")
	}
	sourcePath := os.Getenv("PUBLISH_CROSS_SERVICE_ARTIFACT_PATH")
	sourceSHA := os.Getenv("PUBLISH_CROSS_SERVICE_ARTIFACT_SHA256")
	if !filepath.IsAbs(sourcePath) || publishtarget.ValidateSHA256(sourceSHA) != nil {
		t.Fatal("cross-service acceptance requires an absolute artifact path and lowercase SHA-256")
	}
	info, err := os.Stat(sourcePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		t.Fatalf("cross-service source artifact is invalid: %v", err)
	}

	runner := newFakeAppleRunner()
	runner.resolvePlist = true
	harness := newPublishHarnessWithSource(t, runner, []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"PUBLISH_CODESIGN_IDENTITY=" + testIdentity,
		"PUBLISH_NOTARY_KEYCHAIN_PROFILE=" + testProfile,
	}, sourcePath)
	if harness.sourceSHA != sourceSHA {
		t.Fatalf("cross-service artifact SHA-256 = %s, want %s", harness.sourceSHA, sourceSHA)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	httpServer := httptest.NewServer(mcpfacade.New(harness.service))
	defer httpServer.Close()
	session := connectMCP(t, ctx, httpServer.URL)
	defer session.Close()

	start := callTool[startResult](t, ctx, session, "publish.start", map[string]any{
		"target_id":       targetID,
		"artifact_path":   harness.sourcePath,
		"artifact_sha256": harness.sourceSHA,
		"version":         releaseVersion,
	})
	finished := waitForTerminalJob(t, ctx, session, start.JobID)
	if finished.State != string(publishtarget.StateSucceeded) {
		t.Fatalf("cross-service publish failed: state=%s stage=%s error=%+v",
			finished.State, finished.Stage, finished.Error)
	}
	published := callTool[artifactResult](t, ctx, session, "publish.artifact", map[string]any{
		"job_id": start.JobID,
	})
	sourceEntries := zipEntries(t, harness.sourcePath)
	appName, executableName := appIdentityFromEntries(t, sourceEntries)
	verifyPublishedArtifactForApp(t, published, harness.dataDir, appName, executableName)
	entries := zipEntries(t, published.Path)
	electronFramework := appName +
		"/Contents/Frameworks/Electron Framework.framework/Versions/A/Electron Framework"
	if _, ok := entries[electronFramework]; !ok {
		t.Fatalf("cross-service published zip is missing %s; entries=%v",
			electronFramework, sortedZipNames(entries))
	}
	assertFakeAppleCommandSequence(t, runner.snapshot())

	t.Logf(
		"cross-service fake-Apple E2E: build_artifact=%s source_size=%d source_sha256=%s publish_job=%s published_path=%s published_size=%d published_sha256=%s",
		harness.sourcePath,
		info.Size(),
		harness.sourceSHA,
		start.JobID,
		published.Path,
		published.SizeBytes,
		published.SHA256,
	)
}

func TestProperty5PublishSecretsNeverPersistedOrPassedToChild(t *testing.T) {
	const secret = "publish-provider-secret-sentinel-7f4d9e"
	runner := newFakeAppleRunner()
	runner.secretForError = secret
	harness := newPublishHarness(t, runner, []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"PUBLISH_CODESIGN_IDENTITY=" + testIdentity,
		"PUBLISH_NOTARY_KEYCHAIN_PROFILE=" + testProfile,
		"APPLE_API_KEY=" + secret,
		"APPLE_ID_PASSWORD=" + secret,
		"GITHUB_TOKEN=" + secret,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	httpServer := httptest.NewServer(mcpfacade.New(harness.service))
	defer httpServer.Close()
	session := connectMCP(t, ctx, httpServer.URL)
	defer session.Close()

	started := callToolRaw(t, ctx, session, "publish.start", map[string]any{
		"target_id":       targetID,
		"artifact_path":   harness.sourcePath,
		"artifact_sha256": harness.sourceSHA,
		"version":         releaseVersion,
	})
	var start startResult
	decodeJSON(t, started, &start)
	if err := harness.service.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	succeededStatus := callToolRaw(t, ctx, session, "publish.status", map[string]any{
		"job_id": start.JobID,
	})
	artifact := callToolRaw(t, ctx, session, "publish.artifact", map[string]any{
		"job_id": start.JobID,
	})

	runner.setFailure(secret)
	failedStart := callToolRaw(t, ctx, session, "publish.start", map[string]any{
		"target_id":       targetID,
		"artifact_path":   harness.sourcePath,
		"artifact_sha256": harness.sourceSHA,
		"version":         releaseVersion,
	})
	var failedJob startResult
	decodeJSON(t, failedStart, &failedJob)
	if err := harness.service.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	failedStatus := callToolRaw(t, ctx, session, "publish.status", map[string]any{
		"job_id": failedJob.JobID,
	})
	var failed statusResult
	decodeJSON(t, failedStatus, &failed)
	if failed.State != string(publishtarget.StateFailed) ||
		failed.Error == nil ||
		failed.Error.Code != publishtarget.ErrorPublishFailed {
		t.Fatalf("failed job status = %+v", failed)
	}

	for _, command := range runner.snapshot() {
		if strings.Contains(strings.Join(command.Args, "\n"), secret) {
			t.Fatalf("%s received a secret in argv: %v", command.Name, command.Args)
		}
		if strings.Contains(strings.Join(command.Env, "\n"), secret) ||
			containsEnvironmentName(command.Env, "APPLE_API_KEY") ||
			containsEnvironmentName(command.Env, "APPLE_ID_PASSWORD") ||
			containsEnvironmentName(command.Env, "GITHUB_TOKEN") {
			t.Fatalf("%s received a secret-bearing environment: %v", command.Name, command.Env)
		}
	}

	for _, payload := range [][]byte{
		started,
		succeededStatus,
		artifact,
		failedStart,
		failedStatus,
	} {
		if bytes.Contains(payload, []byte(secret)) {
			t.Fatalf("MCP result contains secret: %s", payload)
		}
	}
	for _, jobID := range []string{start.JobID, failedJob.JobID} {
		jobPath := filepath.Join(harness.jobs.Root(), jobID, "job.json")
		jobJSON, err := os.ReadFile(jobPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(jobJSON, []byte(secret)) {
			t.Fatalf("job JSON contains secret: %s", jobJSON)
		}
		logPath := filepath.Join(harness.jobs.Root(), jobID, "publish.log")
		logData, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(logData, []byte(secret)) {
			t.Fatalf("publish log contains secret: %s", logData)
		}
		if !bytes.Contains(logData, []byte("[REDACTED]")) {
			t.Fatalf("publish log has no redaction evidence: %s", logData)
		}
	}
}

func connectMCP(t *testing.T, ctx context.Context, serverURL string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "polyforge-publish-service-e2e",
		Version: "1.0.0",
	}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: serverURL + "/mcp",
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v", err)
	}
	return session
}

func assertToolCatalog(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	result, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(result.Tools) != 5 {
		t.Fatalf("tools/list returned %d tools, want exactly 5", len(result.Tools))
	}
	tools := make(map[string]*mcp.Tool, len(result.Tools))
	var names []string
	for _, tool := range result.Tools {
		tools[tool.Name] = tool
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "publish.artifact,publish.list,publish.log,publish.start,publish.status"; got != want {
		t.Fatalf("tools/list names = %q, want %q", got, want)
	}

	start := requireToolAnnotations(t, tools, "publish.start")
	if start.ReadOnlyHint || start.IdempotentHint {
		t.Fatalf("publish.start annotations = %+v, want non-read-only and non-idempotent", start)
	}
	for _, name := range []string{"publish.status", "publish.artifact", "publish.list", "publish.log"} {
		annotations := requireToolAnnotations(t, tools, name)
		if !annotations.ReadOnlyHint || !annotations.IdempotentHint {
			t.Fatalf("%s annotations = %+v, want read-only and idempotent", name, annotations)
		}
	}
}

func requireToolAnnotations(
	t *testing.T,
	tools map[string]*mcp.Tool,
	name string,
) *mcp.ToolAnnotations {
	t.Helper()
	tool, ok := tools[name]
	if !ok {
		t.Fatalf("tools/list is missing %s", name)
	}
	if tool.Annotations == nil {
		t.Fatalf("%s has no annotations", name)
	}
	return tool.Annotations
}

func waitForTerminalJob(
	t *testing.T,
	ctx context.Context,
	session *mcp.ClientSession,
	jobID string,
) statusResult {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := callTool[statusResult](t, ctx, session, "publish.status", map[string]any{
			"job_id": jobID,
		})
		if status.JobID != jobID {
			t.Fatalf("publish.status job_id = %q, want %q", status.JobID, jobID)
		}
		switch publishtarget.State(status.State) {
		case publishtarget.StateSucceeded,
			publishtarget.StateFailed,
			publishtarget.StateInterrupted:
			return status
		case publishtarget.StateRunning:
		default:
			t.Fatalf("publish.status returned unknown state %q", status.State)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for publish job %s: %v", jobID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func verifyPublishedArtifact(t *testing.T, published artifactResult, dataDir string) {
	t.Helper()
	verifyPublishedArtifactForApp(t, published, dataDir, appBundleName, fixtureExecutable)
}

func verifyPublishedArtifactForApp(
	t *testing.T,
	published artifactResult,
	dataDir string,
	appName string,
	executableName string,
) {
	t.Helper()
	wantName := strings.TrimSuffix(appName, ".app") + "-" + releaseVersion + "-macos.zip"
	if published.Name != wantName {
		t.Fatalf("artifact name = %q, want %q", published.Name, wantName)
	}
	if published.ContentType != "application/zip" || published.Version != releaseVersion {
		t.Fatalf("artifact metadata = %+v", published)
	}
	if !filepath.IsAbs(published.Path) ||
		!pathWithin(filepath.Join(dataDir, "artifacts"), published.Path) {
		t.Fatalf("artifact path is not absolute inside the store: %q", published.Path)
	}
	info, err := os.Stat(published.Path)
	if err != nil {
		t.Fatalf("stat published artifact: %v", err)
	}
	if !info.Mode().IsRegular() || info.Size() != published.SizeBytes || published.SizeBytes <= 0 {
		t.Fatalf("artifact size metadata = %d, file size = %d", published.SizeBytes, info.Size())
	}
	actualSHA, err := fileSHA256(published.Path)
	if err != nil {
		t.Fatal(err)
	}
	if actualSHA != published.SHA256 {
		t.Fatalf("artifact SHA-256 = %s, want %s", actualSHA, published.SHA256)
	}

	entries := zipEntries(t, published.Path)
	for _, expected := range []string{
		appName + "/Contents/Info.plist",
		appName + "/Contents/MacOS/" + executableName,
		appName + "/Contents/_CodeSignature/CodeResources",
	} {
		if _, ok := entries[expected]; !ok {
			t.Fatalf("published zip is missing %s; entries=%v", expected, sortedZipNames(entries))
		}
	}
	infoPlist := readZipEntry(t, entries[appName+"/Contents/Info.plist"])
	if !bytes.Contains(infoPlist, []byte("<key>CFBundleExecutable</key>")) ||
		!bytes.Contains(infoPlist, []byte("<string>"+executableName+"</string>")) {
		t.Fatalf("Info.plist does not declare %s: %s", executableName, infoPlist)
	}
	if runtime.GOOS == "darwin" {
		extracted := t.TempDir()
		plistPath := writeTempFile(
			t,
			extracted,
			appName+"/Contents/Info.plist",
			infoPlist,
		)
		command := exec.Command("plutil", "-lint", plistPath)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("Info.plist is invalid: %v\n%s", err, output)
		}
	}
}

func appIdentityFromEntries(
	t *testing.T,
	entries map[string]*zip.File,
) (string, string) {
	t.Helper()
	var appNames []string
	var executableNames []string
	for name := range entries {
		parts := strings.Split(strings.TrimPrefix(filepath.ToSlash(name), "/"), "/")
		if len(parts) < 2 {
			continue
		}
		if strings.HasSuffix(parts[0], ".app") {
			appNames = append(appNames, parts[0])
		}
		if len(parts) == 4 &&
			parts[1] == "Contents" &&
			parts[2] == "MacOS" &&
			parts[3] != "" &&
			!strings.HasPrefix(parts[3], "._") {
			executableNames = append(executableNames, parts[3])
		}
	}
	appName, ok := singleUniqueString(appNames)
	if !ok {
		t.Fatalf("source artifact app bundles = %v, want exactly one", uniqueStrings(appNames))
	}
	executableName, ok := singleUniqueString(executableNames)
	if !ok {
		t.Fatalf("source artifact executables = %v, want exactly one", uniqueStrings(executableNames))
	}
	return appName, executableName
}

func singleUniqueString(values []string) (string, bool) {
	unique := uniqueStrings(values)
	if len(unique) != 1 {
		return "", false
	}
	return unique[0], true
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	var result []string
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func assertFakeAppleCommandSequence(t *testing.T, calls []macosdeveloper.Command) {
	t.Helper()
	wantNames := []string{
		"ditto", "plutil", "codesign", "codesign", "ditto",
		"xcrun", "xcrun", "xcrun", "spctl", "ditto",
	}
	if len(calls) != len(wantNames) {
		t.Fatalf("fake Apple command count = %d, want %d", len(calls), len(wantNames))
	}
	for index, want := range wantNames {
		if calls[index].Name != want {
			t.Fatalf("command %d name = %s, want %s", index, calls[index].Name, want)
		}
	}
	if len(calls[5].Args) == 0 || calls[5].Args[0] != "notarytool" {
		t.Fatalf("notarytool command = %v", calls[5].Args)
	}
	if len(calls[6].Args) < 2 || calls[6].Args[0] != "stapler" || calls[6].Args[1] != "staple" {
		t.Fatalf("staple command = %v", calls[6].Args)
	}
}

func callTool[T any](
	t *testing.T,
	ctx context.Context,
	session *mcp.ClientSession,
	name string,
	arguments map[string]any,
) T {
	t.Helper()
	raw := callToolRaw(t, ctx, session, name, arguments)
	var output T
	decodeJSON(t, raw, &output)
	return output
}

func callToolRaw(
	t *testing.T,
	ctx context.Context,
	session *mcp.ClientSession,
	name string,
	arguments map[string]any,
) json.RawMessage {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: arguments,
	})
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	if result.IsError {
		t.Fatalf("%s returned an unexpected error: %s", name, contentText(result))
	}
	if result.StructuredContent == nil {
		t.Fatalf("%s returned no structured content", name)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal %s result: %v", name, err)
	}
	return raw
}

func toolError(
	t *testing.T,
	ctx context.Context,
	session *mcp.ClientSession,
	name string,
	arguments map[string]any,
) toolErrorResult {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: arguments,
	})
	if err != nil {
		t.Fatalf("%s call failed at protocol level: %v", name, err)
	}
	if !result.IsError {
		t.Fatalf("%s unexpectedly succeeded: %+v", name, result.StructuredContent)
	}
	if result.StructuredContent == nil {
		t.Fatalf("%s returned no structured error: %s", name, contentText(result))
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal %s structured error: %v", name, err)
	}
	var output toolErrorResult
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatalf("decode %s structured error: %v\n%s", name, err, raw)
	}
	if output.Code == "" || output.Message == "" {
		t.Fatalf("%s returned incomplete structured error: %+v", name, output)
	}
	return output
}

type toolErrorResult struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	ActiveJobID string `json:"active_job_id,omitempty"`
}

func contentText(result *mcp.CallToolResult) string {
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

func requireToolError(t *testing.T, result toolErrorResult, code string, substrings ...string) {
	t.Helper()
	if result.Code != code {
		t.Fatalf("tool error code = %q, want %q; result=%+v", result.Code, code, result)
	}
	for _, substring := range substrings {
		if !strings.Contains(result.Message, substring) && result.ActiveJobID != substring {
			t.Fatalf("tool error %+v does not contain %q", result, substring)
		}
	}
}

func decodeJSON(t *testing.T, payload []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(payload, target); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, payload)
	}
}

func createSampleAppZip(t *testing.T, root string) string {
	t.Helper()
	fixtureRoot := filepath.Join(serviceRoot(t), "fixtures", "sample-app-artifact")
	infoPlist, err := os.ReadFile(filepath.Join(fixtureRoot, "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.ReadFile(filepath.Join(fixtureRoot, fixtureExecutable))
	if err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "PolyforgeSample-macos.zip")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	writeZipFile(t, writer, appBundleName+"/Contents/Info.plist", infoPlist, 0o600)
	writeZipFile(t, writer, appBundleName+"/Contents/MacOS/"+fixtureExecutable, executable, 0o700)
	if err := writer.Close(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return archivePath
}

func writeZipFile(t *testing.T, writer *zip.Writer, name string, data []byte, mode os.FileMode) {
	t.Helper()
	header := &zip.FileHeader{Name: filepath.ToSlash(name), Method: zip.Deflate}
	header.SetMode(mode)
	entry, err := writer.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(data); err != nil {
		t.Fatal(err)
	}
}

func extractZip(source, destination string) error {
	reader, err := zip.OpenReader(source)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, entry := range reader.File {
		name := filepath.Clean(filepath.FromSlash(entry.Name))
		if name == "." || filepath.IsAbs(name) ||
			name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("zip entry %q escapes extraction root", entry.Name)
		}
		target := filepath.Join(destination, name)
		if !pathWithin(destination, target) {
			return fmt.Errorf("zip entry %q escapes extraction root", entry.Name)
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			input, err := entry.Open()
			if err != nil {
				return err
			}
			linkTargetBytes, readErr := io.ReadAll(input)
			closeErr := input.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			linkTarget := string(linkTargetBytes)
			if linkTarget == "" || filepath.IsAbs(linkTarget) ||
				strings.ContainsRune(linkTarget, '\x00') {
				return fmt.Errorf("zip entry %q has an unsafe symbolic link target", entry.Name)
			}
			resolvedLink := filepath.Clean(filepath.Join(filepath.Dir(target), linkTarget))
			if !pathWithin(destination, resolvedLink) {
				return fmt.Errorf("zip entry %q has an escaping symbolic link target", entry.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			if err := os.Symlink(linkTarget, target); err != nil {
				return err
			}
			continue
		}
		if !entry.Mode().IsRegular() {
			return fmt.Errorf("zip entry %q is not a regular file", entry.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		input, err := entry.Open()
		if err != nil {
			return err
		}
		mode := entry.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if err != nil {
			input.Close()
			return err
		}
		_, copyErr := io.Copy(output, input)
		inputErr := input.Close()
		outputErr := output.Close()
		if copyErr != nil {
			return copyErr
		}
		if inputErr != nil {
			return inputErr
		}
		if outputErr != nil {
			return outputErr
		}
	}
	return nil
}

func zipDirectory(source, destination string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("zip source is not a directory")
	}
	file, err := os.Create(destination)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(file)
	root := filepath.Dir(source)
	walkErr := filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relative)
		if entry.IsDir() {
			header.Name += "/"
			header.Method = zip.Store
		} else if entry.Type()&os.ModeSymlink != 0 {
			header.Method = zip.Store
		} else {
			header.Method = zip.Deflate
		}
		output, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_, err = io.WriteString(output, linkTarget)
			return err
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(output, input)
		closeErr := input.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	closeWriterErr := writer.Close()
	closeFileErr := file.Close()
	if walkErr != nil {
		return walkErr
	}
	if closeWriterErr != nil {
		return closeWriterErr
	}
	return closeFileErr
}

func zipEntries(t *testing.T, archivePath string) map[string]*zip.File {
	t.Helper()
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		t.Fatalf("open published zip: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	return entries
}

func readZipEntry(t *testing.T, entry *zip.File) []byte {
	t.Helper()
	reader, err := entry.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sortedZipNames(entries map[string]*zip.File) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func writeTempFile(t *testing.T, root, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if !pathWithin(root, path) {
		t.Fatalf("temp file %q escapes root", name)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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

func containsEnvironmentName(environment []string, name string) bool {
	prefix := name + "="
	for _, item := range environment {
		if strings.HasPrefix(item, prefix) {
			return true
		}
	}
	return false
}

func serviceRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve integration test path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), ".."))
}
