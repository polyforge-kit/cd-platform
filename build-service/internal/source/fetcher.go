package source

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/secure"
)

const authHeaderEnv = "BUILD_GIT_AUTH_HEADER"

type Fetcher struct{}

func New() *Fetcher {
	return &Fetcher{}
}

func (f *Fetcher) CheckPrerequisites(ctx context.Context) error {
	if _, err := exec.LookPath("git"); err != nil {
		return &buildtarget.BuildError{
			Code:    buildtarget.ErrorPrerequisiteMissing,
			Message: "git executable is not available",
			Cause:   err,
		}
	}
	cmd := exec.CommandContext(ctx, "git", "--version")
	if err := cmd.Run(); err != nil {
		return &buildtarget.BuildError{
			Code:    buildtarget.ErrorPrerequisiteMissing,
			Message: "git executable cannot be run",
			Cause:   err,
		}
	}
	return nil
}

func (f *Fetcher) Fetch(ctx context.Context, source buildtarget.SourceConfig, ref, workspace string, log io.Writer) (string, error) {
	if err := validateRef(ref); err != nil {
		return "", invalidArgument(err.Error())
	}
	if err := validateURL(source.URL); err != nil {
		return "", invalidArgument(err.Error())
	}
	if isLocal(source.URL) && source.TokenEnv != "" {
		return "", invalidArgument("token_env is not allowed for a local source")
	}

	repo := filepath.Join(workspace, "repo")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return "", fmt.Errorf("create workspace: %w", err)
	}

	var secrets []string
	extraEnv := []string{"GIT_TERMINAL_PROMPT=0"}
	if source.TokenEnv != "" {
		token, ok := os.LookupEnv(source.TokenEnv)
		if !ok || token == "" {
			return "", invalidArgument("configured Git token environment variable is missing or empty")
		}
		credentials := base64.StdEncoding.EncodeToString([]byte(source.Username + ":" + token))
		header := "Authorization: Basic " + credentials
		secrets = append(secrets, token, credentials, header)
		extraEnv = append(extraEnv, authHeaderEnv+"="+header)
	}

	env := secure.WithoutEnv(os.Environ(), authHeaderEnv, source.TokenEnv)
	env = append(env, extraEnv...)
	output := secure.NewRedactingWriter(log, secrets...)

	if _, err := runGit(ctx, output, env, nil, "init", repo); err != nil {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "git init failed", Cause: err}
	}
	if _, err := runGit(ctx, output, env, nil, "-C", repo, "remote", "add", "origin", source.URL); err != nil {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "git remote configuration failed", Cause: err}
	}

	fmt.Fprintf(output, "$ git fetch %s %s\n", source.URL, ref)
	fetchArgs := []string{"-C", repo}
	if source.TokenEnv != "" {
		fetchArgs = append(fetchArgs, "--config-env=http.extraHeader="+authHeaderEnv)
	}
	fetchArgs = append(fetchArgs, "fetch", "--depth", "1", "--no-tags", "origin", ref)
	if _, err := runGit(ctx, output, env, nil, fetchArgs...); err != nil {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "git fetch failed", Cause: err}
	}
	if _, err := runGit(ctx, output, env, nil, "-C", repo, "checkout", "--detach", "FETCH_HEAD"); err != nil {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "git checkout failed", Cause: err}
	}

	commit, err := runGit(ctx, output, env, nil, "-C", repo, "rev-parse", "HEAD")
	if err != nil {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "resolve commit failed", Cause: err}
	}
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return "", &buildtarget.BuildError{Code: buildtarget.ErrorBuildFailed, Message: "git returned an empty commit SHA"}
	}
	return commit, nil
}

func runGit(ctx context.Context, output io.Writer, env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	cmd.Stdin = stdin
	var captured bytes.Buffer
	cmd.Stdout = io.MultiWriter(output, &captured)
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return captured.String(), nil
}

func validateRef(ref string) error {
	if ref == "" || strings.TrimSpace(ref) != ref || strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid git ref")
	}
	if strings.ContainsAny(ref, "\x00\r\n\t ") {
		return fmt.Errorf("invalid git ref")
	}
	return nil
}

func validateURL(raw string) error {
	if filepath.IsAbs(raw) {
		info, err := os.Stat(raw)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("local git repository is not accessible")
		}
		return nil
	}
	if isLocal(raw) {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme != "file" || parsed.User != nil {
			return fmt.Errorf("invalid local git URL")
		}
		if parsed.Host != "" && parsed.Host != "localhost" {
			return fmt.Errorf("invalid local git URL")
		}
		path, err := url.PathUnescape(parsed.Path)
		if err != nil || !filepath.IsAbs(path) {
			return fmt.Errorf("invalid local git URL")
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("local git repository is not accessible")
		}
		return nil
	}
	if strings.Contains(raw, "\n") || strings.Contains(raw, "\r") || strings.HasPrefix(raw, "-") {
		return fmt.Errorf("invalid git URL")
	}
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Scheme == "https" && parsed.User == nil && parsed.Host != "" {
		return nil
	}
	if err == nil && parsed.Scheme == "ssh" && parsed.Host != "" {
		if parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return fmt.Errorf("SSH URL must not contain a password")
			}
		}
		return nil
	}
	if strings.Contains(raw, "@") && strings.Contains(raw, ":") && !strings.Contains(raw, "://") {
		return nil
	}
	return fmt.Errorf("unsupported git URL")
}

func isLocal(raw string) bool {
	return filepath.IsAbs(raw) || strings.HasPrefix(raw, "file://")
}

func invalidArgument(message string) error {
	return &buildtarget.BuildError{
		Code:    buildtarget.ErrorInvalidArgument,
		Message: message,
	}
}
