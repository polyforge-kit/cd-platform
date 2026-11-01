package integration_test

import (
	"context"
	"debug/macho"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/artifact"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/jobstore"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/plugins/macosdeveloper"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publish"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/sourceartifact"
)

// TestRealAppleDeveloperIDAcceptance never runs real Apple commands unless the
// operator explicitly opts in and supplies Keychain references.
func TestRealAppleDeveloperIDAcceptance(t *testing.T) {
	if os.Getenv("PUBLISH_REAL_APPLE_ACCEPTANCE") != "1" {
		t.Skip("set PUBLISH_REAL_APPLE_ACCEPTANCE=1 with Developer ID Keychain credentials")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("real Developer ID signing and notarization require macOS")
	}
	if os.Getenv("PUBLISH_CODESIGN_IDENTITY") == "" {
		t.Fatal("PUBLISH_CODESIGN_IDENTITY is required for real Apple acceptance")
	}
	if os.Getenv("PUBLISH_NOTARY_KEYCHAIN_PROFILE") == "" {
		t.Fatal("PUBLISH_NOTARY_KEYCHAIN_PROFILE is required for real Apple acceptance")
	}

	sourcePath := os.Getenv("PUBLISH_REAL_APPLE_ARTIFACT_PATH")
	if !filepath.IsAbs(sourcePath) {
		t.Fatal("PUBLISH_REAL_APPLE_ARTIFACT_PATH must be an absolute unsigned or re-signable .app zip")
	}
	info, err := os.Stat(sourcePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		t.Fatalf("real acceptance source artifact is invalid: %v", err)
	}
	version := os.Getenv("PUBLISH_REAL_APPLE_VERSION")
	if version == "" {
		version = "0.0.0-real-acceptance"
	}
	sourceSHA, err := fileSHA256(sourcePath)
	if err != nil {
		t.Fatal(err)
	}

	dataDir := t.TempDir()
	plugin := macosdeveloper.New()
	registry := publishtarget.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	if err := plugin.CheckPrerequisites(ctx); err != nil {
		t.Fatal(err)
	}
	jobs, err := jobstore.New(filepath.Join(dataDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := sourceartifact.New([]string{filepath.Dir(sourcePath)})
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
		publish.Options{PublishTimeout: 40 * time.Minute},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer waitCancel()
		_ = service.Wait(waitCtx)
	})

	started, err := service.Start(ctx, publishtarget.StartRequest{
		TargetID:       targetID,
		ArtifactPath:   sourcePath,
		ArtifactSHA256: sourceSHA,
		ReleaseVersion: version,
	})
	if err != nil {
		t.Fatal(err)
	}
	finished := waitForDirectTerminalJob(t, ctx, service, started.JobID)
	if finished.State != publishtarget.StateSucceeded {
		t.Fatalf("real Apple publish failed: state=%s stage=%s error=%+v",
			finished.State, finished.Stage, finished.Error)
	}
	published, err := service.Artifact(ctx, started.JobID)
	if err != nil {
		t.Fatal(err)
	}

	extracted := t.TempDir()
	runAcceptanceCommand(t, "ditto", "-x", "-k", published.Path, extracted)
	appPath := findAcceptanceApp(t, extracted)
	runAcceptanceCommand(t, "plutil", "-lint", filepath.Join(appPath, "Contents", "Info.plist"))
	runAcceptanceCommand(t, "codesign", "--verify", "--deep", "--strict", "--verbose=2", appPath)
	runAcceptanceCommand(t, "xcrun", "stapler", "validate", appPath)
	runAcceptanceCommand(t, "spctl", "--assess", "--type", "execute", "--verbose=4", appPath)
	requireMachOExecutable(t, appPath)

	actualSHA, err := fileSHA256(published.Path)
	if err != nil {
		t.Fatal(err)
	}
	if actualSHA != published.SHA256 {
		t.Fatalf("published artifact SHA-256 = %s, want %s", actualSHA, published.SHA256)
	}
	t.Logf(
		"real Apple acceptance verified: job=%s source_size=%d source_sha256=%s artifact=%s size=%d sha256=%s app=%s",
		started.JobID,
		info.Size(),
		sourceSHA,
		published.Path,
		published.SizeBytes,
		published.SHA256,
		appPath,
	)
}

func waitForDirectTerminalJob(
	t *testing.T,
	ctx context.Context,
	service *publish.Service,
	jobID string,
) publishtarget.Job {
	t.Helper()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		job, err := service.Status(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.State.Terminal() {
			return job
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for real Apple publish %s: %v", jobID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func findAcceptanceApp(t *testing.T, root string) string {
	t.Helper()
	var appPath string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), ".app") {
			return nil
		}
		if appPath != "" {
			return fmt.Errorf("multiple .app bundles found")
		}
		appPath = path
		return filepath.SkipDir
	})
	if err != nil {
		t.Fatal(err)
	}
	if appPath == "" {
		t.Fatal("no .app bundle found in real acceptance artifact")
	}
	return appPath
}

func requireMachOExecutable(t *testing.T, appPath string) {
	t.Helper()
	output, err := exec.Command(
		"plutil",
		"-extract",
		"CFBundleExecutable",
		"raw",
		"-o",
		"-",
		filepath.Join(appPath, "Contents", "Info.plist"),
	).Output()
	if err != nil {
		t.Fatalf("read CFBundleExecutable: %v", err)
	}
	executable := strings.TrimSpace(string(output))
	if executable == "" || filepath.Base(executable) != executable {
		t.Fatalf("unsafe CFBundleExecutable %q", executable)
	}
	file, err := macho.Open(filepath.Join(appPath, "Contents", "MacOS", executable))
	if err != nil {
		t.Fatalf("application executable is not Mach-O: %v", err)
	}
	defer file.Close()
}

func runAcceptanceCommand(t *testing.T, name string, args ...string) {
	t.Helper()
	output, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", name, err, output)
	}
}
