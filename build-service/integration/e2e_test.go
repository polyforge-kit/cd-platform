package integration_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xt-line/polyforge-kit/build-service/internal/app"
	"github.com/xt-line/polyforge-kit/build-service/internal/artifact"
	"github.com/xt-line/polyforge-kit/build-service/internal/build"
	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/jobstore"
	"github.com/xt-line/polyforge-kit/build-service/internal/mcpfacade"
	"github.com/xt-line/polyforge-kit/build-service/internal/plugins/macoselectron"
	"github.com/xt-line/polyforge-kit/build-service/internal/source"
)

const (
	targetID      = "macos-electron"
	artifactName  = "PolyforgeElectronSample-macos.zip"
	appBundleName = "PolyforgeElectronSample.app"
)

type startResult struct {
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type jobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type artifactResult struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

type statusResult struct {
	JobID          string            `json:"job_id"`
	TargetID       string            `json:"target_id"`
	State          string            `json:"state"`
	Stage          string            `json:"stage"`
	RequestedRef   string            `json:"requested_ref"`
	ResolvedCommit string            `json:"resolved_commit"`
	CreatedAt      time.Time         `json:"created_at"`
	FinishedAt     *time.Time        `json:"finished_at"`
	Error          *jobError         `json:"error"`
	Artifact       *artifactMetadata `json:"artifact"`
}

type artifactMetadata struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

func TestMCPEndToEndMacOSBuild(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the MVP macOS plugin requires darwin")
	}

	root := buildServiceRoot(t)
	repository, commit := createFixtureRepository(t, filepath.Join(root, "fixtures", "sample-electron-app"))
	dataDir := e2eDataDir(t)
	targetsDir := filepath.Join(dataDir, "targets")
	writeTargetConfig(t, targetsDir, repository)

	registry := buildtarget.NewRegistry()
	plugin := macoselectron.New()
	if err := registry.Register(plugin); err != nil {
		t.Fatalf("register macOS Electron plugin: %v", err)
	}
	targets, err := app.LoadTargets(targetsDir, registry)
	if err != nil {
		t.Fatalf("load target config: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := source.New().CheckPrerequisites(ctx); err != nil {
		t.Fatalf("check git prerequisite: %v", err)
	}
	if err := plugin.CheckPrerequisites(ctx); err != nil {
		t.Fatalf("check macOS Electron prerequisites: %v", err)
	}

	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatalf("create job store: %v", err)
	}
	if _, err := jobs.InterruptRunning(time.Now().UTC()); err != nil {
		t.Fatalf("interrupt stale jobs: %v", err)
	}
	artifacts, err := artifact.NewLocalStore(dataDir)
	if err != nil {
		t.Fatalf("create artifact store: %v", err)
	}
	service, err := build.NewService(targets, jobs, source.New(), registry, artifacts, build.Options{
		BuildTimeout: 9 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create build service: %v", err)
	}
	t.Cleanup(func() {
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer waitCancel()
		_ = service.Wait(waitCtx)
	})

	httpServer := httptest.NewServer(mcpfacade.New(service))
	defer httpServer.Close()

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "polyforge-build-service-e2e",
		Version: "1.0.0",
	}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: httpServer.URL + "/mcp",
	}, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v", err)
	}
	defer session.Close()

	assertToolCatalog(t, ctx, session)
	assertUnknownTarget(t, ctx, session)
	assertReservedTargetsAreNotRegistered(t, ctx, session)
	assertUnknownJob(t, ctx, session)

	started := callTool[startResult](t, ctx, session, "build.start", map[string]any{
		"target_id": targetID,
		"ref":       "main",
	})
	if started.JobID == "" || started.State != string(buildtarget.StateRunning) {
		t.Fatalf("build.start result = %+v", started)
	}

	busy := toolError(t, ctx, session, "build.start", map[string]any{
		"target_id": targetID,
		"ref":       "main",
	})
	requireToolError(t, busy, buildtarget.ErrorBuildBusy, started.JobID)

	notReady := toolError(t, ctx, session, "build.artifact", map[string]any{
		"job_id": started.JobID,
	})
	requireToolError(t, notReady, buildtarget.ErrorArtifactNotReady)

	finished := waitForTerminalJob(t, ctx, session, started.JobID)
	if finished.State != string(buildtarget.StateSucceeded) {
		t.Fatalf("build failed: state=%s stage=%s error=%+v", finished.State, finished.Stage, finished.Error)
	}
	if finished.TargetID != targetID || finished.RequestedRef != "main" {
		t.Fatalf("finished job identity = %+v", finished)
	}
	if finished.ResolvedCommit != commit {
		t.Fatalf("resolved commit = %q, want %q", finished.ResolvedCommit, commit)
	}
	if finished.FinishedAt == nil || finished.Artifact == nil {
		t.Fatalf("finished job is missing final metadata: %+v", finished)
	}

	artifactResult := callTool[artifactResult](t, ctx, session, "build.artifact", map[string]any{
		"job_id": started.JobID,
	})
	verifyArtifact(t, artifactResult, dataDir)

	t.Logf("MCP E2E artifact: path=%s size=%d sha256=%s commit=%s job=%s",
		artifactResult.Path,
		artifactResult.SizeBytes,
		artifactResult.SHA256,
		finished.ResolvedCommit,
		started.JobID,
	)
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
	if got, want := strings.Join(names, ","), "build.artifact,build.list,build.log,build.start,build.status"; got != want {
		t.Fatalf("tools/list names = %q, want %q", got, want)
	}

	start := requireToolAnnotations(t, tools, "build.start")
	if start.ReadOnlyHint || start.IdempotentHint {
		t.Fatalf("build.start annotations = %+v, want non-read-only and non-idempotent", start)
	}
	for _, name := range []string{"build.status", "build.artifact", "build.list", "build.log"} {
		annotations := requireToolAnnotations(t, tools, name)
		if !annotations.ReadOnlyHint || !annotations.IdempotentHint {
			t.Fatalf("%s annotations = %+v, want read-only and idempotent", name, annotations)
		}
	}
}

func requireToolAnnotations(t *testing.T, tools map[string]*mcp.Tool, name string) *mcp.ToolAnnotations {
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

func assertUnknownTarget(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	message := toolError(t, ctx, session, "build.start", map[string]any{
		"target_id": "not-configured",
	})
	requireToolError(t, message, buildtarget.ErrorInvalidTarget)
}

func assertReservedTargetsAreNotRegistered(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	for _, targetID := range []string{"ios", "android", "web"} {
		message := toolError(t, ctx, session, "build.start", map[string]any{
			"target_id": targetID,
		})
		requireToolError(t, message, buildtarget.ErrorInvalidTarget)
	}
}

func assertUnknownJob(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	for _, toolName := range []string{"build.status", "build.artifact"} {
		message := toolError(t, ctx, session, toolName, map[string]any{
			"job_id": "job-does-not-exist",
		})
		requireToolError(t, message, buildtarget.ErrorJobNotFound)
	}
}

func waitForTerminalJob(t *testing.T, ctx context.Context, session *mcp.ClientSession, jobID string) statusResult {
	t.Helper()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := callTool[statusResult](t, ctx, session, "build.status", map[string]any{
			"job_id": jobID,
		})
		if status.JobID != jobID {
			t.Fatalf("build.status job_id = %q, want %q", status.JobID, jobID)
		}
		switch buildtarget.State(status.State) {
		case buildtarget.StateSucceeded, buildtarget.StateFailed, buildtarget.StateInterrupted:
			return status
		case buildtarget.StateRunning:
		default:
			t.Fatalf("build.status returned unknown state %q", status.State)
		}

		select {
		case <-ctx.Done():
			t.Fatalf("wait for job %s: %v", jobID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func verifyArtifact(t *testing.T, artifact artifactResult, dataDir string) {
	t.Helper()
	if artifact.Name != artifactName {
		t.Fatalf("artifact name = %q, want %q", artifact.Name, artifactName)
	}
	if artifact.ContentType != "application/zip" {
		t.Fatalf("artifact content type = %q", artifact.ContentType)
	}
	if !filepath.IsAbs(artifact.Path) || !pathWithin(filepath.Join(dataDir, "artifacts"), artifact.Path) {
		t.Fatalf("artifact path is not absolute within the artifact store: %q", artifact.Path)
	}
	info, err := os.Stat(artifact.Path)
	if err != nil {
		t.Fatalf("stat artifact: %v", err)
	}
	if !info.Mode().IsRegular() || info.Size() != artifact.SizeBytes || artifact.SizeBytes <= 0 {
		t.Fatalf("artifact size metadata = %d, file size = %d", artifact.SizeBytes, info.Size())
	}
	actualHash, err := fileSHA256(artifact.Path)
	if err != nil {
		t.Fatalf("hash artifact: %v", err)
	}
	if !strings.EqualFold(actualHash, artifact.SHA256) {
		t.Fatalf("artifact sha256 = %s, want %s", actualHash, artifact.SHA256)
	}

	entries := zipEntries(t, artifact.Path)
	infoPlistEntry := appBundleName + "/Contents/Info.plist"
	if _, ok := entries[infoPlistEntry]; !ok {
		t.Fatalf("artifact zip is missing %s; entries=%v", infoPlistEntry, sortedZipNames(entries))
	}

	extractDir := t.TempDir()
	infoPlistPath := extractZipEntry(t, entries[infoPlistEntry], extractDir, infoPlistEntry)
	plutil := exec.Command("plutil", "-lint", infoPlistPath)
	if output, err := plutil.CombinedOutput(); err != nil {
		t.Fatalf("Info.plist is invalid: %v\n%s", err, output)
	}

	executableCommand := exec.Command("plutil", "-extract", "CFBundleExecutable", "raw", "-o", "-", infoPlistPath)
	executableBytes, err := executableCommand.CombinedOutput()
	if err != nil {
		t.Fatalf("read CFBundleExecutable: %v\n%s", err, executableBytes)
	}
	executableName := strings.TrimSpace(string(executableBytes))
	if executableName == "" || filepath.Base(executableName) != executableName {
		t.Fatalf("CFBundleExecutable = %q", executableName)
	}
	executableEntryName := appBundleName + "/Contents/MacOS/" + executableName
	executableEntry, ok := entries[executableEntryName]
	if !ok {
		t.Fatalf("artifact zip is missing %s; entries=%v", executableEntryName, sortedZipNames(entries))
	}
	executablePath := extractZipEntry(t, executableEntry, extractDir, executableEntryName)
	verifyMachOContainsARM64(t, executablePath)

	frameworkEntryName := appBundleName +
		"/Contents/Frameworks/Electron Framework.framework/Versions/A/Electron Framework"
	frameworkEntry, ok := entries[frameworkEntryName]
	if !ok {
		t.Fatalf("artifact zip is missing %s; entries=%v", frameworkEntryName, sortedZipNames(entries))
	}
	frameworkPath := extractZipEntry(t, frameworkEntry, extractDir, frameworkEntryName)
	verifyMachOContainsARM64(t, frameworkPath)
}

func verifyMachOContainsARM64(t *testing.T, executablePath string) {
	t.Helper()
	if fatFile, err := macho.OpenFat(executablePath); err == nil {
		defer fatFile.Close()
		if len(fatFile.Arches) == 0 {
			t.Fatal("universal Mach-O contains no architectures")
		}
		for _, arch := range fatFile.Arches {
			if arch.Cpu == macho.CpuArm64 {
				return
			}
		}
		t.Fatal("universal Mach-O does not contain arm64")
	}

	binary, err := macho.Open(executablePath)
	if err != nil {
		t.Fatalf("app executable is not a valid thin or universal Mach-O file: %v", err)
	}
	defer binary.Close()
	if binary.Cpu != macho.CpuArm64 {
		t.Fatalf("Mach-O CPU = %v, want arm64", binary.Cpu)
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
	var output T
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatalf("decode %s result: %v\n%s", name, err, raw)
	}
	return output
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

func zipEntries(t *testing.T, archivePath string) map[string]*zip.File {
	t.Helper()
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		t.Fatalf("open artifact zip: %v", err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
	})
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	return entries
}

func extractZipEntry(t *testing.T, entry *zip.File, root, name string) string {
	t.Helper()
	if !entry.Mode().IsRegular() {
		t.Fatalf("zip entry %s is not a regular file", name)
	}
	source, err := entry.Open()
	if err != nil {
		t.Fatalf("open zip entry %s: %v", name, err)
	}
	defer source.Close()

	destination := filepath.Join(root, filepath.FromSlash(name))
	if !pathWithin(root, destination) {
		t.Fatalf("zip entry %s escapes extraction root", name)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatalf("create extraction directory: %v", err)
	}
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		t.Fatalf("create extracted file: %v", err)
	}
	if _, err := io.Copy(file, source); err != nil {
		file.Close()
		t.Fatalf("extract zip entry %s: %v", name, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close extracted file: %v", err)
	}
	return destination
}

func sortedZipNames(entries map[string]*zip.File) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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

func createFixtureRepository(t *testing.T, fixtureDir string) (string, string) {
	t.Helper()
	repository := filepath.Join(t.TempDir(), "sample-macos-app")
	if err := copyFixture(fixtureDir, repository); err != nil {
		t.Fatalf("copy Electron fixture: %v", err)
	}
	runGit(t, repository, "init", "-b", "main")
	runGit(t, repository, "add", ".")
	runGit(t, repository,
		"-c", "user.name=Polyforge E2E",
		"-c", "user.email=e2e@example.invalid",
		"commit", "-m", "fixture",
	)
	commit := strings.TrimSpace(runGit(t, repository, "rev-parse", "HEAD"))
	if len(commit) != 40 {
		t.Fatalf("fixture commit = %q", commit)
	}
	return repository, commit
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

func writeTargetConfig(t *testing.T, targetsDir, repository string) {
	t.Helper()
	if err := os.MkdirAll(targetsDir, 0o700); err != nil {
		t.Fatalf("create targets directory: %v", err)
	}
	target := map[string]any{
		"id":     targetID,
		"plugin": macoselectron.PluginID,
		"source": map[string]any{
			"kind": "git",
			"url":  repository,
			"ref":  "main",
		},
		"settings": map[string]any{
			"project_dir":   ".",
			"output_dir":    "dist",
			"artifact_name": appBundleName,
		},
	}
	data, err := json.MarshalIndent(target, "", "  ")
	if err != nil {
		t.Fatalf("marshal target config: %v", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(targetsDir, "macos-electron.json"), data, 0o600); err != nil {
		t.Fatalf("write target config: %v", err)
	}
}

func copyFixture(sourceRoot, destinationRoot string) error {
	return filepath.WalkDir(sourceRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return os.MkdirAll(destinationRoot, 0o700)
		}
		if entry.IsDir() {
			if entry.Name() == "node_modules" || entry.Name() == "dist" || entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(destinationRoot, relative), 0o700)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		destination, err := os.OpenFile(
			filepath.Join(destinationRoot, relative),
			os.O_CREATE|os.O_WRONLY|os.O_TRUNC,
			0o600,
		)
		if err != nil {
			return err
		}
		if _, err := io.Copy(destination, source); err != nil {
			destination.Close()
			return err
		}
		return destination.Close()
	})
}

func e2eDataDir(t *testing.T) string {
	t.Helper()
	if os.Getenv("POLYFORGE_KEEP_E2E") != "1" {
		return t.TempDir()
	}
	dir := "/tmp/polyforge-build-service-e2e"
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("clear persistent E2E directory: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create persistent E2E directory: %v", err)
	}
	return dir
}

func buildServiceRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve integration test path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), ".."))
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
