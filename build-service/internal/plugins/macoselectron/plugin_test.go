package macoselectron

import (
	"context"
	"debug/macho"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

func TestValidateSettings(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name: "valid",
			raw:  `{"project_dir":".","output_dir":"dist","artifact_name":"Sample.app"}`,
		},
		{
			name:    "unknown field",
			raw:     `{"project_dir":".","output_dir":"dist","artifact_name":"Sample.app","token":"secret"}`,
			wantErr: "settings must match",
		},
		{
			name:    "absolute project",
			raw:     `{"project_dir":"/tmp/project","output_dir":"dist","artifact_name":"Sample.app"}`,
			wantErr: "project_dir must be a relative path",
		},
		{
			name:    "escaping output",
			raw:     `{"project_dir":".","output_dir":"../dist","artifact_name":"Sample.app"}`,
			wantErr: "output_dir must stay inside",
		},
		{
			name:    "artifact with directory",
			raw:     `{"project_dir":".","output_dir":"dist","artifact_name":"nested/Sample.app"}`,
			wantErr: "artifact_name must be a simple",
		},
		{
			name:    "artifact without app suffix",
			raw:     `{"project_dir":".","output_dir":"dist","artifact_name":"Sample"}`,
			wantErr: "artifact_name must be a simple",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := New().Validate(json.RawMessage(test.raw))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Validate() error = %v, want containing %q", err, test.wantErr)
			}
			var coded buildtarget.CodedError
			if !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
				t.Fatalf("Validate() error code = %v, want %s", err, buildtarget.ErrorInvalidArgument)
			}
		})
	}
}

func TestBuildRequiresPackageLock(t *testing.T) {
	workspace := t.TempDir()
	projectDir := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "package.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := New().Build(context.Background(), testBuildRequest(workspace))
	var coded buildtarget.CodedError
	if err == nil || !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
		t.Fatalf("Build() error = %v, want invalid_argument", err)
	}
	if !strings.Contains(err.Error(), "package-lock.json is required") {
		t.Fatalf("Build() error = %v", err)
	}
}

func TestBuildRejectsOutputSymlinkEscape(t *testing.T) {
	workspace := t.TempDir()
	projectDir := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"package.json", "package-lock.json"} {
		if err := os.WriteFile(filepath.Join(projectDir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(projectDir, "safe")); err != nil {
		t.Fatal(err)
	}

	request := testBuildRequest(workspace)
	request.Settings = json.RawMessage(
		`{"project_dir":".","output_dir":"safe/dist","artifact_name":"Sample.app"}`,
	)
	_, err := New().Build(context.Background(), request)
	var coded buildtarget.CodedError
	if err == nil || !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
		t.Fatalf("Build() error = %v, want invalid_argument", err)
	}
}

func TestCreateContainedDirectoryRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "build")); err != nil {
		t.Fatal(err)
	}
	if _, err := createContainedDirectory(root, "build"); err == nil {
		t.Fatal("createContainedDirectory() accepted an escaping symlink")
	}
}

func TestBuildForwardsSanitizedEnvironmentToChildProcesses(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS bundle validation requires plutil and Mach-O")
	}

	workspace := t.TempDir()
	projectDir := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"package.json", "package-lock.json"} {
		if err := os.WriteFile(filepath.Join(projectDir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	builderPath := filepath.Join(projectDir, "node_modules", ".bin", "electron-builder")
	if err := os.MkdirAll(filepath.Dir(builderPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(builderPath, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}

	type invocation struct {
		name string
		env  []string
	}
	var invocations []invocation
	plugin := New()
	plugin.run = func(
		_ context.Context,
		name string,
		args []string,
		_ string,
		env []string,
		_ io.Writer,
		_ io.Writer,
	) error {
		invocations = append(invocations, invocation{name: name, env: append([]string(nil), env...)})
		switch {
		case name == "npm":
			return nil
		case filepath.Base(name) == "electron-builder":
			outputDir := argumentValue(args, "--config.directories.output=")
			return createValidAppBundle(t, outputDir, "Sample.app")
		case name == "ditto":
			return os.WriteFile(args[len(args)-1], []byte("zip"), 0o600)
		default:
			t.Fatalf("unexpected child process %q", name)
			return nil
		}
	}

	credentials := map[string]string{
		"NPM_TOKEN":                   "npm-token-sentinel",
		"NODE_AUTH_TOKEN":             "node-auth-token-sentinel",
		"CSC_LINK":                    "csc-link-sentinel",
		"CSC_NAME":                    "csc-name-sentinel",
		"CSC_KEY_PASSWORD":            "csc-password-sentinel",
		"CSC_IDENTITY_AUTO_DISCOVERY": "true",
		"APPLE_ID":                    "apple-id-sentinel",
		"APPLE_APP_SPECIFIC_PASSWORD": "apple-password-sentinel",
		"APPLE_TEAM_ID":               "apple-team-sentinel",
		"APPLE_API_KEY":               "apple-api-key-sentinel",
		"APPLE_API_KEY_ID":            "apple-key-id-sentinel",
		"APPLE_API_ISSUER":            "apple-issuer-sentinel",
		"APPLE_KEYCHAIN":              "apple-keychain-sentinel",
		"APPLE_KEYCHAIN_PROFILE":      "apple-profile-sentinel",
		"GH_TOKEN":                    "gh-token-sentinel",
		"GITHUB_TOKEN":                "github-token-sentinel",
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "SAFE_VALUE=kept"}
	for name, value := range credentials {
		env = append(env, name+"="+value)
	}

	candidate, err := plugin.Build(context.Background(), buildtarget.BuildRequest{
		Workspace: workspace,
		Settings: json.RawMessage(
			`{"project_dir":".","output_dir":"dist","artifact_name":"Sample.app"}`,
		),
		Log: io.Discard,
		Env: env,
	})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if candidate.FileName != "Sample-macos.zip" || candidate.ContentType != "application/zip" {
		t.Fatalf("Build() candidate = %+v", candidate)
	}
	if len(invocations) != 3 {
		t.Fatalf("child process count = %d, want 3", len(invocations))
	}

	for _, invocation := range invocations {
		joined := strings.Join(invocation.env, "\n")
		for name, value := range credentials {
			if name == "CSC_IDENTITY_AUTO_DISCOVERY" {
				continue
			}
			if strings.Contains(joined, name+"=") || strings.Contains(joined, value) {
				t.Errorf("%s inherited credential %s", invocation.name, name)
			}
		}
		if !containsEnv(invocation.env, "SAFE_VALUE=kept") {
			t.Errorf("%s did not inherit safe environment", invocation.name)
		}
		if containsEnv(invocation.env, "CSC_IDENTITY_AUTO_DISCOVERY=true") {
			t.Errorf("%s inherited credential auto-discovery setting", invocation.name)
		}
		if !containsEnv(invocation.env, "CSC_IDENTITY_AUTO_DISCOVERY=false") {
			t.Errorf("%s did not explicitly disable signing identity discovery", invocation.name)
		}
	}
}

func TestFindUniqueAppBundle(t *testing.T) {
	tests := []struct {
		name    string
		apps    []string
		wantErr string
	}{
		{name: "none", wantErr: "no matching app bundle"},
		{name: "one", apps: []string{"nested/Sample.app"}},
		{name: "multiple", apps: []string{"one/Sample.app", "two/Sample.app"}, wantErr: "multiple matching"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outputDir := t.TempDir()
			for _, relative := range test.apps {
				if err := os.MkdirAll(filepath.Join(outputDir, relative), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			appPath, err := findUniqueAppBundle(outputDir, "Sample.app")
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("findUniqueAppBundle() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("findUniqueAppBundle() error = %v", err)
			}
			if filepath.Base(appPath) != "Sample.app" {
				t.Fatalf("findUniqueAppBundle() = %q", appPath)
			}
		})
	}
}

func testBuildRequest(workspace string) buildtarget.BuildRequest {
	return buildtarget.BuildRequest{
		Workspace: workspace,
		Settings: json.RawMessage(
			`{"project_dir":".","output_dir":"dist","artifact_name":"Sample.app"}`,
		),
		Log: io.Discard,
		Env: os.Environ(),
	}
}

func createValidAppBundle(t *testing.T, outputDir, artifactName string) error {
	t.Helper()
	appPath := filepath.Join(outputDir, artifactName)
	contents := filepath.Join(appPath, "Contents")
	macOSDir := filepath.Join(contents, "MacOS")
	frameworkDir := filepath.Join(contents, "Frameworks", "Electron Framework.framework", "Versions", "A")
	if err := os.MkdirAll(macOSDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(frameworkDir, 0o700); err != nil {
		return err
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleExecutable</key><string>SampleMain</string></dict></plist>
`
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0o600); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if !isARM64MachO(executable) {
		return errors.New("test executable is not an arm64 Mach-O")
	}
	if err := copyExecutable(executable, filepath.Join(macOSDir, "SampleMain")); err != nil {
		return err
	}
	if err := copyExecutable(executable, filepath.Join(frameworkDir, "Electron Framework")); err != nil {
		return err
	}
	versionsDir := filepath.Dir(frameworkDir)
	frameworkRoot := filepath.Dir(versionsDir)
	if err := os.Symlink("A", filepath.Join(versionsDir, "Current")); err != nil {
		return err
	}
	return os.Symlink("Versions/Current/Electron Framework", filepath.Join(frameworkRoot, "Electron Framework"))
}

func isARM64MachO(path string) bool {
	if fatFile, err := macho.OpenFat(path); err == nil {
		defer fatFile.Close()
		for _, arch := range fatFile.Arches {
			if arch.Cpu == macho.CpuArm64 {
				return true
			}
		}
		return false
	}
	binary, err := macho.Open(path)
	if err != nil {
		return false
	}
	defer binary.Close()
	return binary.Cpu == macho.CpuArm64
}

func copyExecutable(sourcePath, destinationPath string) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := os.OpenFile(destinationPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(destination, source); err != nil {
		destination.Close()
		return err
	}
	return destination.Close()
}

func argumentValue(args []string, prefix string) string {
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return strings.TrimPrefix(arg, prefix)
		}
	}
	return ""
}

func containsEnv(env []string, expected string) bool {
	for _, entry := range env {
		if entry == expected {
			return true
		}
	}
	return false
}
