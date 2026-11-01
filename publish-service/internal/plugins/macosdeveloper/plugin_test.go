package macosdeveloper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

const (
	testIdentity = "Developer ID Application: Polyforge Test"
	testProfile  = "polyforge-notary-test"
	testSecret   = "apple-api-key-sentinel-value"
)

var validSettings = json.RawMessage(`{
	"input_format": "app_zip",
	"distribution_format": "zip",
	"output_dir": "output",
	"signing_identity_env": "PUBLISH_CODESIGN_IDENTITY",
	"notary_profile_env": "PUBLISH_NOTARY_KEYCHAIN_PROFILE"
}`)

type fakeRunner struct {
	handler func(Command) error
	calls   []Command
}

func (r *fakeRunner) Run(ctx context.Context, command Command) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	copied := command
	copied.Args = append([]string(nil), command.Args...)
	copied.Env = append([]string(nil), command.Env...)
	r.calls = append(r.calls, copied)
	return r.handler(command)
}

func TestValidateSettings(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "valid", raw: string(validSettings)},
		{
			name:    "unknown field",
			raw:     `{"input_format":"app_zip","distribution_format":"zip","output_dir":"output","signing_identity_env":"PUBLISH_CODESIGN_IDENTITY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE","api_key":"secret"}`,
			wantErr: "settings must match",
		},
		{
			name:    "wrong input",
			raw:     `{"input_format":"app","distribution_format":"zip","output_dir":"output","signing_identity_env":"PUBLISH_CODESIGN_IDENTITY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "input_format must be app_zip",
		},
		{
			name:    "wrong distribution",
			raw:     `{"input_format":"app_zip","distribution_format":"dmg","output_dir":"output","signing_identity_env":"PUBLISH_CODESIGN_IDENTITY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "distribution_format must be zip",
		},
		{
			name:    "escaping output",
			raw:     `{"input_format":"app_zip","distribution_format":"zip","output_dir":"../output","signing_identity_env":"PUBLISH_CODESIGN_IDENTITY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "output_dir must stay inside",
		},
		{
			name:    "absolute output",
			raw:     `{"input_format":"app_zip","distribution_format":"zip","output_dir":"/tmp/output","signing_identity_env":"PUBLISH_CODESIGN_IDENTITY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "output_dir must be a relative directory",
		},
		{
			name:    "invalid identity env",
			raw:     `{"input_format":"app_zip","distribution_format":"zip","output_dir":"output","signing_identity_env":"BAD-NAME","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "signing_identity_env must be an environment variable name",
		},
		{
			name:    "secret identity setting",
			raw:     `{"input_format":"app_zip","distribution_format":"zip","output_dir":"output","signing_identity_env":"APPLE_API_KEY","notary_profile_env":"PUBLISH_NOTARY_KEYCHAIN_PROFILE"}`,
			wantErr: "must reference a non-secret Keychain identifier",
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
			requirePublishCode(t, err, publishtarget.ErrorInvalidArgument)
		})
	}
}

func TestPublishRunsExactDeveloperIDSequence(t *testing.T) {
	var log bytes.Buffer
	runner := newFakeAppleRunner(t, `{"id":"submission-123","status":"Accepted"}`, writeValidAppTree)
	plugin := NewWithConfig(Config{
		Runner:   runner,
		LookPath: func(string) (string, error) { return "/usr/bin/fake", nil },
	})

	request := validPublishRequest(t)
	request.Log = &log
	request.Env = append(request.Env,
		"PUBLISH_CODESIGN_IDENTITY="+testIdentity,
		"PUBLISH_NOTARY_KEYCHAIN_PROFILE="+testProfile,
		"APPLE_API_KEY="+testSecret,
		"LANG=C",
	)

	candidate, err := plugin.Publish(context.Background(), request)
	if err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	if candidate.FileName != "PolyforgeSample-1.2.3-macos.zip" ||
		candidate.ContentType != "application/zip" ||
		!strings.HasSuffix(candidate.Path, candidate.FileName) {
		t.Fatalf("candidate = %+v", candidate)
	}
	if len(runner.calls) != 10 {
		t.Fatalf("command count = %d, want 10", len(runner.calls))
	}

	wantNames := []string{
		"ditto", "plutil", "codesign", "codesign", "ditto",
		"xcrun", "xcrun", "xcrun", "spctl", "ditto",
	}
	for index, want := range wantNames {
		if runner.calls[index].Name != want {
			t.Errorf("command %d name = %s, want %s", index, runner.calls[index].Name, want)
		}
	}
	workspace, err := filepath.EvalSymlinks(request.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	appPath := filepath.Join(workspace, "work", "extracted", "PolyforgeSample.app")
	assertCommandArgs(t, runner.calls[0], "-x", "-k", request.SourceArtifact.Path, filepath.Join(workspace, "work", "extracted"))
	assertCommandArgs(t, runner.calls[2],
		"--force", "--deep", "--options", "runtime", "--timestamp", "--sign", testIdentity, appPath)
	assertCommandArgs(t, runner.calls[3], "--verify", "--deep", "--strict", "--verbose=2", appPath)
	assertCommandArgs(t, runner.calls[5],
		"notarytool", "submit", filepath.Join(workspace, "work", "notarization.zip"),
		"--wait", "--keychain-profile", testProfile, "--output-format", "json")
	assertCommandArgs(t, runner.calls[6], "stapler", "staple", appPath)
	assertCommandArgs(t, runner.calls[7], "stapler", "validate", appPath)
	assertCommandArgs(t, runner.calls[8], "--assess", "--type", "execute", "--verbose=4", appPath)
	assertCommandArgs(t, runner.calls[9], "-c", "-k", "--keepParent", appPath, candidate.Path)

	for _, command := range runner.calls {
		argv := strings.Join(command.Args, "\n")
		env := strings.Join(command.Env, "\n")
		if strings.Contains(argv, testSecret) || strings.Contains(env, testSecret) ||
			strings.Contains(env, "APPLE_API_KEY=") {
			t.Fatalf("%s received a secret in argv or environment", command.Name)
		}
		if !containsEnvironment(command.Env, "LANG=C") {
			t.Errorf("%s did not retain the safe allowlisted environment", command.Name)
		}
		if !containsEnvironment(command.Env, "PUBLISH_CODESIGN_IDENTITY="+testIdentity) ||
			!containsEnvironment(command.Env, "PUBLISH_NOTARY_KEYCHAIN_PROFILE="+testProfile) {
			t.Errorf("%s did not receive Keychain references", command.Name)
		}
	}
	if strings.Contains(log.String(), testSecret) {
		t.Fatalf("publish log contains secret: %s", log.String())
	}
	if !strings.Contains(log.String(), "[REDACTED]") {
		t.Fatalf("publish log has no redaction evidence: %s", log.String())
	}
}

func TestPublishRequiresKeychainReferences(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{
			name: "missing identity",
			env:  []string{"PATH=/usr/bin:/bin", "PUBLISH_NOTARY_KEYCHAIN_PROFILE=" + testProfile},
			want: "signing identity is not configured",
		},
		{
			name: "missing profile",
			env:  []string{"PATH=/usr/bin:/bin", "PUBLISH_CODESIGN_IDENTITY=" + testIdentity},
			want: "notary credential profile is not configured",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &fakeRunner{handler: func(Command) error {
				t.Fatal("runner should not be called without Keychain references")
				return nil
			}}
			plugin := NewWithConfig(Config{
				Runner:   runner,
				LookPath: func(string) (string, error) { return "/usr/bin/fake", nil },
			})
			request := validPublishRequest(t)
			request.Env = test.env

			_, err := plugin.Publish(context.Background(), request)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Publish() error = %v, want %q", err, test.want)
			}
			requirePublishCode(t, err, publishtarget.ErrorPrerequisiteMissing)
			if len(runner.calls) != 0 {
				t.Fatalf("runner calls = %d, want 0", len(runner.calls))
			}
		})
	}
}

func TestCheckPrerequisitesReportsMissingTool(t *testing.T) {
	plugin := NewWithConfig(Config{
		Runner: &fakeRunner{handler: func(Command) error { return nil }},
		LookPath: func(name string) (string, error) {
			if name == "codesign" {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
	})
	err := plugin.CheckPrerequisites(context.Background())
	if err == nil || !strings.Contains(err.Error(), "codesign executable is not available") {
		t.Fatalf("CheckPrerequisites() error = %v", err)
	}
	requirePublishCode(t, err, publishtarget.ErrorPrerequisiteMissing)
}

func TestPublishRejectsNotaryFailures(t *testing.T) {
	tests := []struct {
		name   string
		output string
	}{
		{name: "rejected", output: `{"id":"submission-123","status":"Invalid"}`},
		{name: "malformed JSON", output: `not-json`},
		{name: "missing status", output: `{"id":"submission-123"}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := newFakeAppleRunner(t, test.output, writeValidAppTree)
			plugin := NewWithConfig(Config{
				Runner:   runner,
				LookPath: func(string) (string, error) { return "/usr/bin/fake", nil },
			})
			_, err := plugin.Publish(context.Background(), validPublishRequest(t))
			if err == nil {
				t.Fatal("Publish() unexpectedly succeeded")
			}
			requirePublishCode(t, err, publishtarget.ErrorPublishFailed)
		})
	}
}

func TestPublishRejectsInvalidExtractedBundles(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, string)
		want    string
	}{
		{
			name: "non app content",
			prepare: func(t *testing.T, root string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, "README.txt"), []byte("not an app"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "exactly one application bundle",
		},
		{
			name: "multiple apps",
			prepare: func(t *testing.T, root string) {
				t.Helper()
				writeValidAppBundle(t, filepath.Join(root, "One.app"), "One")
				writeValidAppBundle(t, filepath.Join(root, "Two.app"), "Two")
			},
			want: "exactly one application bundle",
		},
		{
			name: "symlink escape",
			prepare: func(t *testing.T, root string) {
				t.Helper()
				target := filepath.Join(t.TempDir(), "outside")
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(root, "escape")); err != nil {
					t.Fatal(err)
				}
			},
			want: "escaping symbolic link",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := newFakeAppleRunner(t, `{"id":"submission-123","status":"Accepted"}`, test.prepare)
			plugin := NewWithConfig(Config{
				Runner:   runner,
				LookPath: func(string) (string, error) { return "/usr/bin/fake", nil },
			})
			_, err := plugin.Publish(context.Background(), validPublishRequest(t))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Publish() error = %v, want %q", err, test.want)
			}
			requirePublishCode(t, err, publishtarget.ErrorPublishFailed)
		})
	}
}

func TestPublishRejectsOutputDirectorySymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs platform-specific privileges")
	}
	request := validPublishRequest(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(request.Workspace, "output")); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{handler: func(Command) error {
		t.Fatal("runner should not be called after output containment fails")
		return nil
	}}
	plugin := NewWithConfig(Config{
		Runner:   runner,
		LookPath: func(string) (string, error) { return "/usr/bin/fake", nil },
	})

	_, err := plugin.Publish(context.Background(), request)
	if err == nil || !strings.Contains(err.Error(), "output_dir is outside the workspace") {
		t.Fatalf("Publish() error = %v", err)
	}
	requirePublishCode(t, err, publishtarget.ErrorInvalidArgument)
	if len(runner.calls) != 0 {
		t.Fatalf("runner calls = %d, want 0", len(runner.calls))
	}
}

func newFakeAppleRunner(
	t *testing.T,
	notaryOutput string,
	prepare func(*testing.T, string),
) *fakeRunner {
	t.Helper()
	return &fakeRunner{handler: func(command Command) error {
		switch command.Name {
		case "ditto":
			if len(command.Args) >= 2 && command.Args[0] == "-x" {
				root := command.Args[len(command.Args)-1]
				if err := os.MkdirAll(root, 0o700); err != nil {
					return err
				}
				prepare(t, root)
				return nil
			}
			if len(command.Args) >= 1 && command.Args[0] == "-c" {
				return os.WriteFile(command.Args[len(command.Args)-1], []byte("fake zip"), 0o600)
			}
		case "plutil":
			_, err := fmt.Fprintln(command.Stdout, "PolyforgeSample")
			return err
		case "codesign":
			if len(command.Args) > 0 && command.Args[0] == "--force" {
				_, err := fmt.Fprintf(command.Stderr, "codesign diagnostic contains %s\n", testSecret)
				return err
			}
			return nil
		case "xcrun":
			if len(command.Args) > 0 && command.Args[0] == "notarytool" {
				_, err := io.WriteString(command.Stdout, notaryOutput)
				return err
			}
			return nil
		case "spctl":
			return nil
		}
		return fmt.Errorf("unexpected command %s %v", command.Name, command.Args)
	}}
}

func writeValidAppTree(t *testing.T, root string) {
	t.Helper()
	writeValidAppBundle(t, filepath.Join(root, "PolyforgeSample.app"), "PolyforgeSample")
}

func writeValidAppBundle(t *testing.T, appPath, executable string) {
	t.Helper()
	contents := filepath.Join(appPath, "Contents")
	macOS := filepath.Join(contents, "MacOS")
	if err := os.MkdirAll(macOS, 0o700); err != nil {
		t.Fatal(err)
	}
	infoPlist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleExecutable</key><string>` + executable + `</string></dict></plist>
`
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(infoPlist), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(macOS, executable), []byte("fixture executable"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func validPublishRequest(t *testing.T) publishtarget.PublishRequest {
	t.Helper()
	workspace := t.TempDir()
	sourcePath := filepath.Join(t.TempDir(), "PolyforgeSample-macos.zip")
	if err := os.WriteFile(sourcePath, []byte("source zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	return publishtarget.PublishRequest{
		TargetID:       "macos-developer-id",
		ReleaseVersion: "1.2.3",
		SourceArtifact: publishtarget.SourceArtifact{
			Name:      filepath.Base(sourcePath),
			Path:      sourcePath,
			SizeBytes: int64(len("source zip")),
			SHA256:    strings.Repeat("a", 64),
		},
		Workspace: workspace,
		Settings:  validSettings,
		Log:       io.Discard,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + t.TempDir(),
			"PUBLISH_CODESIGN_IDENTITY=" + testIdentity,
			"PUBLISH_NOTARY_KEYCHAIN_PROFILE=" + testProfile,
		},
	}
}

func assertCommandArgs(t *testing.T, command Command, want ...string) {
	t.Helper()
	if len(command.Args) != len(want) {
		t.Fatalf("%s args = %v, want %v", command.Name, command.Args, want)
	}
	for index := range want {
		if command.Args[index] != want[index] {
			t.Fatalf("%s args[%d] = %q, want %q", command.Name, index, command.Args[index], want[index])
		}
	}
}

func containsEnvironment(env []string, expected string) bool {
	for _, item := range env {
		if item == expected {
			return true
		}
	}
	return false
}

func requirePublishCode(t *testing.T, err error, code string) {
	t.Helper()
	var coded publishtarget.CodedError
	if !errors.As(err, &coded) || coded.ErrorCode() != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}
