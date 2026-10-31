package source

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

func TestFetchLocalFixture(t *testing.T) {
	repository, commit := createGitRepository(t)
	workspace := t.TempDir()
	var log bytes.Buffer

	resolved, err := New().Fetch(context.Background(), buildtarget.SourceConfig{
		Kind: "git",
		URL:  repository,
		Ref:  "main",
	}, "main", workspace, &log)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if resolved != commit {
		t.Fatalf("resolved commit = %q, want %q", resolved, commit)
	}
	content, err := os.ReadFile(filepath.Join(workspace, "repo", "README.md"))
	if err != nil {
		t.Fatalf("read fetched fixture: %v", err)
	}
	if string(content) != "fixture\n" {
		t.Fatalf("fetched content = %q", content)
	}
}

func TestFetchRejectsInvalidRef(t *testing.T) {
	repository, _ := createGitRepository(t)
	_, err := New().Fetch(context.Background(), buildtarget.SourceConfig{
		Kind: "git",
		URL:  repository,
		Ref:  "main",
	}, "--upload-pack=evil", t.TempDir(), &bytes.Buffer{})
	if err == nil {
		t.Fatal("Fetch accepted an option-like ref")
	}
	var coded buildtarget.CodedError
	if !strings.Contains(err.Error(), "invalid") || !errors.As(err, &coded) || coded.ErrorCode() != buildtarget.ErrorInvalidArgument {
		t.Fatalf("Fetch error = %v", err)
	}
}

func TestFetchRejectsGitURLWithUserinfo(t *testing.T) {
	_, err := New().Fetch(context.Background(), buildtarget.SourceConfig{
		Kind: "git",
		URL:  "https://user:password@example.com/group/repo.git",
		Ref:  "main",
	}, "main", t.TempDir(), &bytes.Buffer{})
	if err == nil {
		t.Fatal("Fetch accepted URL userinfo")
	}
}

func TestTokenOnlyTravelsInGitChildEnvironment(t *testing.T) {
	const tokenEnv = "POLYFORGE_TEST_GIT_TOKEN"
	const token = "token-sentinel-1f90d37e"
	binDir := t.TempDir()
	argsCapture := filepath.Join(t.TempDir(), "args")
	envCapture := filepath.Join(t.TempDir(), "env")
	script := `#!/bin/sh
printf '%s\n' "$@" >> "$POLYFORGE_ARGS_CAPTURE"
env >> "$POLYFORGE_ENV_CAPTURE"
case "$*" in
  *"rev-parse HEAD"*)
    printf '0123456789abcdef0123456789abcdef01234567\n'
    ;;
esac
exit 0
`
	writeExecutable(t, filepath.Join(binDir, "git"), script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("POLYFORGE_ARGS_CAPTURE", argsCapture)
	t.Setenv("POLYFORGE_ENV_CAPTURE", envCapture)
	t.Setenv(tokenEnv, token)

	var log bytes.Buffer
	commit, err := New().Fetch(context.Background(), buildtarget.SourceConfig{
		Kind:     "git",
		URL:      "https://gitlab.example.com/group/repo.git",
		Ref:      "main",
		TokenEnv: tokenEnv,
		Username: "oauth2",
	}, "main", t.TempDir(), &log)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if commit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("commit = %q", commit)
	}

	args, err := os.ReadFile(argsCapture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), token) {
		t.Fatalf("git argv contains token: %s", args)
	}
	if !strings.Contains(string(args), "--config-env=http.extraHeader=BUILD_GIT_AUTH_HEADER") {
		t.Fatalf("git argv does not use config-env: %s", args)
	}

	childEnv, err := os.ReadFile(envCapture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(childEnv), token) || strings.Contains(string(childEnv), tokenEnv+"=") {
		t.Fatalf("git child environment contains raw token or token variable")
	}
	if !strings.Contains(string(childEnv), authHeaderEnv+"=") {
		t.Fatalf("git child environment is missing authorization header")
	}
	if strings.Contains(log.String(), token) {
		t.Fatalf("git log contains token: %s", log.String())
	}
}

func TestTokenInGitOutputIsRedacted(t *testing.T) {
	const tokenEnv = "POLYFORGE_TEST_GIT_TOKEN"
	const token = "token-sentinel-output-d4c9"
	binDir := t.TempDir()
	script := `#!/bin/sh
printf 'header=%s\n' "$BUILD_GIT_AUTH_HEADER" >&2
printf 'token=%s\n' "$POLYFORGE_TEST_GIT_TOKEN" >&2
exit 1
`
	writeExecutable(t, filepath.Join(binDir, "git"), script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(tokenEnv, token)

	var log bytes.Buffer
	_, err := New().Fetch(context.Background(), buildtarget.SourceConfig{
		Kind:     "git",
		URL:      "https://gitlab.example.com/group/repo.git",
		Ref:      "main",
		TokenEnv: tokenEnv,
		Username: "oauth2",
	}, "main", t.TempDir(), &log)
	if err == nil {
		t.Fatal("Fetch succeeded")
	}
	if strings.Contains(log.String(), token) {
		t.Fatalf("git log contains sentinel token: %s", log.String())
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("fetch error contains sentinel token: %v", err)
	}
}

func createGitRepository(t *testing.T) (string, string) {
	t.Helper()
	repository := t.TempDir()
	if err := os.WriteFile(filepath.Join(repository, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCommand(t, repository, "git", "init", "-b", "main")
	runCommand(t, repository, "git", "add", "README.md")
	runCommand(t, repository, "git", "-c", "user.name=Polyforge Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture")
	return repository, strings.TrimSpace(runCommand(t, repository, "git", "rev-parse", "HEAD"))
}

func runCommand(t *testing.T, dir, executable string, args ...string) string {
	t.Helper()
	command := exec.Command(executable, args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", executable, strings.Join(args, " "), err, output)
	}
	return string(output)
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}
