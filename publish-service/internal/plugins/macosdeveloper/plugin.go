package macosdeveloper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
	"github.com/polyforge-kit/cd-platform/publish-service/internal/secure"
)

const PluginID = "macos-developer-id"

var (
	appBundlePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,127}\.app$`)
	safeIDPattern    = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)
)

type Settings struct {
	InputFormat        string `json:"input_format"`
	DistributionFormat string `json:"distribution_format"`
	OutputDir          string `json:"output_dir"`
	SigningIdentityEnv string `json:"signing_identity_env"`
	NotaryProfileEnv   string `json:"notary_profile_env"`
}

type Command struct {
	Name   string
	Args   []string
	Dir    string
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

type CommandRunner interface {
	Run(ctx context.Context, command Command) error
}

type Config struct {
	Runner   CommandRunner
	LookPath func(string) (string, error)
}

type Plugin struct {
	runner   CommandRunner
	lookPath func(string) (string, error)
}

func New() *Plugin {
	return NewWithConfig(Config{})
}

func NewWithConfig(config Config) *Plugin {
	if config.Runner == nil {
		config.Runner = systemRunner{}
	}
	if config.LookPath == nil {
		config.LookPath = exec.LookPath
	}
	return &Plugin{runner: config.Runner, lookPath: config.LookPath}
}

func (p *Plugin) ID() string {
	return PluginID
}

func (p *Plugin) Validate(raw json.RawMessage) error {
	_, err := parseSettings(raw)
	return err
}

func (p *Plugin) EnvironmentNames(raw json.RawMessage) ([]string, error) {
	settings, err := parseSettings(raw)
	if err != nil {
		return nil, err
	}
	return []string{settings.SigningIdentityEnv, settings.NotaryProfileEnv}, nil
}

func (p *Plugin) SecretEnvironmentValues(_ json.RawMessage, env []string) []string {
	values := secure.SensitiveValues(env)
	for _, item := range env {
		name, value, ok := strings.Cut(item, "=")
		if ok && value != "" && strings.HasPrefix(strings.ToUpper(name), "APPLE_") {
			values = append(values, value)
		}
	}
	return values
}

func (p *Plugin) CheckPrerequisites(ctx context.Context) error {
	for _, executable := range []string{"ditto", "plutil", "codesign", "xcrun", "spctl"} {
		if _, err := p.lookPath(executable); err != nil {
			return &publishtarget.PublishError{
				Code:    publishtarget.ErrorPrerequisiteMissing,
				Message: executable + " executable is not available",
				Cause:   err,
			}
		}
	}
	return nil
}

func (p *Plugin) Publish(
	ctx context.Context,
	request publishtarget.PublishRequest,
) (publishtarget.ArtifactCandidate, error) {
	if request.Workspace == "" {
		return publishtarget.ArtifactCandidate{}, invalid("workspace is required")
	}
	if request.SourceArtifact.Path == "" {
		return publishtarget.ArtifactCandidate{}, invalid("source artifact path is required")
	}
	if request.Env == nil {
		return publishtarget.ArtifactCandidate{}, invalid("publish environment is required")
	}
	settings, err := parseSettings(request.Settings)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, err
	}

	identity := secure.Value(request.Env, settings.SigningIdentityEnv)
	if identity == "" {
		return publishtarget.ArtifactCandidate{}, prerequisite("signing identity is not configured")
	}
	profile := secure.Value(request.Env, settings.NotaryProfileEnv)
	if profile == "" {
		return publishtarget.ArtifactCandidate{}, prerequisite("notary credential profile is not configured")
	}
	if hasControlCharacters(identity) || strings.HasPrefix(identity, "-") {
		return publishtarget.ArtifactCandidate{}, invalid("signing identity is invalid")
	}
	if hasControlCharacters(profile) || strings.HasPrefix(profile, "-") {
		return publishtarget.ArtifactCandidate{}, invalid("notary credential profile is invalid")
	}
	childEnv := secure.Environment(
		request.Env,
		settings.SigningIdentityEnv,
		settings.NotaryProfileEnv,
	)

	workspace, err := filepath.Abs(request.Workspace)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, invalid("workspace path is invalid")
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return publishtarget.ArtifactCandidate{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorPublishFailed,
			Message: "could not create the publish workspace",
			Cause:   err,
		}
	}
	workDir, err := createContainedDirectory(workspace, "work")
	if err != nil {
		return publishtarget.ArtifactCandidate{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorPublishFailed,
			Message: "could not create the publish work directory",
			Cause:   err,
		}
	}
	outputDir, err := createContainedDirectory(workspace, settings.OutputDir)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, invalid("output_dir is outside the workspace")
	}
	extractedDir, err := replaceContainedDirectory(workspace, filepath.Join("work", "extracted"))
	if err != nil {
		return publishtarget.ArtifactCandidate{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorPublishFailed,
			Message: "could not create the extraction directory",
			Cause:   err,
		}
	}

	secrets := p.SecretEnvironmentValues(request.Settings, request.Env)
	log := secure.NewRedactingWriter(request.Log, secrets...)
	if request.Log == nil {
		log = secure.NewRedactingWriter(io.Discard, secrets...)
	}
	defer log.Flush()

	if err := p.execute(
		ctx,
		Command{
			Name: "ditto",
			Args: []string{"-x", "-k", request.SourceArtifact.Path, extractedDir},
			Env:  childEnv,
		},
		log,
		nil,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("artifact extraction failed", err)
	}
	if err := validateTreeSymlinks(extractedDir); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("artifact contains an escaping symbolic link", err)
	}
	appPath, err := findUniqueApp(extractedDir)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("artifact must contain exactly one application bundle", err)
	}
	if !appBundlePattern.MatchString(filepath.Base(appPath)) || strings.Contains(filepath.Base(appPath), "..") {
		return publishtarget.ArtifactCandidate{}, publishFailed("application bundle name is unsafe", nil)
	}
	executable, err := readBundleExecutable(ctx, p, appPath, childEnv, log)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, err
	}
	if err := requireRegularFileWithin(appPath, filepath.Join("Contents", "MacOS", executable)); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("application executable is missing or unsafe", err)
	}

	if err := p.execute(
		ctx,
		Command{
			Name: "codesign",
			Args: []string{
				"--force",
				"--deep",
				"--options", "runtime",
				"--timestamp",
				"--sign", identity,
				appPath,
			},
			Env: childEnv,
		},
		log,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("application signing failed", err)
	}
	if err := p.execute(
		ctx,
		Command{
			Name: "codesign",
			Args: []string{"--verify", "--deep", "--strict", "--verbose=2", appPath},
			Env:  childEnv,
		},
		log,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("application signature verification failed", err)
	}

	notarizationZip := filepath.Join(workDir, "notarization.zip")
	if err := p.execute(
		ctx,
		Command{
			Name: "ditto",
			Args: []string{"-c", "-k", "--keepParent", appPath, notarizationZip},
			Env:  childEnv,
		},
		log,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("could not create the notarization archive", err)
	}

	var notaryOutput bytes.Buffer
	if err := p.execute(
		ctx,
		Command{
			Name: "xcrun",
			Args: []string{
				"notarytool", "submit", notarizationZip,
				"--wait",
				"--keychain-profile", profile,
				"--output-format", "json",
			},
			Env: childEnv,
		},
		&notaryOutput,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("notarization submission failed", err)
	}
	submission, err := parseNotaryResult(notaryOutput.Bytes())
	if err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("notarization returned an invalid result", err)
	}
	if !strings.EqualFold(submission.Status, "Accepted") {
		return publishtarget.ArtifactCandidate{}, &publishtarget.PublishError{
			Code:    publishtarget.ErrorPublishFailed,
			Message: "notarization was not accepted",
		}
	}
	safeSubmissionID := "unavailable"
	if safeIDPattern.MatchString(submission.ID) {
		safeSubmissionID = submission.ID
	}
	fmt.Fprintf(log, "notarization submission id=%s status=%s\n", safeSubmissionID, submission.Status)

	for _, argument := range []string{"staple", "validate"} {
		if err := p.execute(
			ctx,
			Command{
				Name: "xcrun",
				Args: []string{"stapler", argument, appPath},
				Env:  childEnv,
			},
			log,
			log,
		); err != nil {
			return publishtarget.ArtifactCandidate{}, publishFailed("notarization ticket "+argument+" failed", err)
		}
	}
	if err := p.execute(
		ctx,
		Command{
			Name: "spctl",
			Args: []string{"--assess", "--type", "execute", "--verbose=4", appPath},
			Env:  childEnv,
		},
		log,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("Gatekeeper assessment failed", err)
	}

	stem := strings.TrimSuffix(filepath.Base(appPath), ".app")
	archiveName := stem + "-" + request.ReleaseVersion + "-macos.zip"
	archivePath := filepath.Join(outputDir, archiveName)
	if err := p.execute(
		ctx,
		Command{
			Name: "ditto",
			Args: []string{"-c", "-k", "--keepParent", appPath, archivePath},
			Env:  childEnv,
		},
		log,
		log,
	); err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("could not create the distribution archive", err)
	}
	return candidateFor(archivePath, archiveName, outputDir)
}

func (p *Plugin) execute(
	ctx context.Context,
	command Command,
	stdout io.Writer,
	stderr io.Writer,
) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}
	command.Stdout = stdout
	command.Stderr = stderr
	if _, err := fmt.Fprintf(stderr, "$ %s %s\n", command.Name, strings.Join(command.Args, " ")); err != nil {
		return err
	}
	return p.runner.Run(ctx, command)
}

type systemRunner struct{}

func (systemRunner) Run(ctx context.Context, command Command) error {
	process := exec.CommandContext(ctx, command.Name, command.Args...)
	process.Dir = command.Dir
	process.Env = command.Env
	process.Stdout = command.Stdout
	process.Stderr = command.Stderr
	return process.Run()
}

func parseSettings(raw json.RawMessage) (Settings, error) {
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, invalid("settings must match the publish target schema")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Settings{}, invalid("settings must contain exactly one JSON object")
	}
	if settings.InputFormat != "app_zip" {
		return Settings{}, invalid("input_format must be app_zip")
	}
	if settings.DistributionFormat != "zip" {
		return Settings{}, invalid("distribution_format must be zip")
	}
	if err := validateRelativeDirectory(settings.OutputDir); err != nil {
		return Settings{}, err
	}
	for field, value := range map[string]string{
		"signing_identity_env": settings.SigningIdentityEnv,
		"notary_profile_env":   settings.NotaryProfileEnv,
	} {
		if !secure.ValidEnvironmentName(value) {
			return Settings{}, invalid(field + " must be an environment variable name")
		}
		if secure.IsSensitiveName(value) {
			return Settings{}, invalid(field + " must reference a non-secret Keychain identifier")
		}
	}
	return settings, nil
}

func validateRelativeDirectory(value string) error {
	if value == "" || filepath.IsAbs(value) {
		return invalid("output_dir must be a relative directory")
	}
	if strings.ContainsAny(value, "\x00\r\n") {
		return invalid("output_dir contains invalid characters")
	}
	cleaned := filepath.Clean(value)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return invalid("output_dir must stay inside the workspace")
	}
	return nil
}

func createContainedDirectory(root, relative string) (string, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(root, filepath.Clean(relative))
	if err := os.MkdirAll(candidate, 0o700); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if !pathWithin(resolvedRoot, resolved) {
		return "", fmt.Errorf("directory escapes root")
	}
	return resolved, nil
}

func replaceContainedDirectory(root, relative string) (string, error) {
	candidate, err := containedPath(root, relative)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(candidate); err != nil {
		return "", err
	}
	return createContainedDirectory(root, relative)
}

func containedPath(root, relative string) (string, error) {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(absoluteRoot, filepath.Clean(relative))
	if !pathWithin(absoluteRoot, candidate) {
		return "", fmt.Errorf("path escapes root")
	}
	return candidate, nil
}

func validateTreeSymlinks(root string) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink == 0 {
			return nil
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if !pathWithin(resolvedRoot, resolved) {
			return fmt.Errorf("symbolic link escapes extraction root")
		}
		return nil
	})
}

func findUniqueApp(root string) (string, error) {
	var appPath string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), ".app") {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("application bundle is a symbolic link")
		}
		if appPath != "" {
			return fmt.Errorf("multiple application bundles found")
		}
		appPath = path
		return filepath.SkipDir
	})
	if err != nil {
		return "", err
	}
	if appPath == "" {
		return "", fmt.Errorf("no application bundle found")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolvedApp, err := filepath.EvalSymlinks(appPath)
	if err != nil {
		return "", err
	}
	if !pathWithin(resolvedRoot, resolvedApp) {
		return "", fmt.Errorf("application bundle escapes extraction root")
	}
	return resolvedApp, nil
}

func readBundleExecutable(
	ctx context.Context,
	p *Plugin,
	appPath string,
	env []string,
	log io.Writer,
) (string, error) {
	infoPath := filepath.Join(appPath, "Contents", "Info.plist")
	if err := requireRegularFileWithin(appPath, filepath.Join("Contents", "Info.plist")); err != nil {
		return "", publishFailed("application Info.plist is missing or unsafe", err)
	}
	var output bytes.Buffer
	if err := p.execute(
		ctx,
		Command{
			Name: "plutil",
			Args: []string{"-extract", "CFBundleExecutable", "raw", "-o", "-", infoPath},
			Env:  env,
		},
		&output,
		log,
	); err != nil {
		return "", publishFailed("could not read the application executable name", err)
	}
	executable := strings.TrimSpace(output.String())
	if executable == "" ||
		executable == "." ||
		executable == ".." ||
		filepath.Base(executable) != executable ||
		strings.HasPrefix(executable, "-") ||
		hasControlCharacters(executable) {
		return "", publishFailed("application executable name is unsafe", nil)
	}
	return executable, nil
}

func requireRegularFileWithin(root, relative string) error {
	candidate := filepath.Join(root, filepath.Clean(relative))
	info, err := os.Lstat(candidate)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("file is a symbolic link")
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("path is not a regular file")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return err
	}
	if !pathWithin(resolvedRoot, resolved) {
		return fmt.Errorf("file escapes application bundle")
	}
	return nil
}

type notaryResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func parseNotaryResult(data []byte) (notaryResult, error) {
	var result notaryResult
	if err := json.Unmarshal(data, &result); err != nil {
		return notaryResult{}, err
	}
	if result.Status == "" {
		return notaryResult{}, fmt.Errorf("status is missing")
	}
	return result, nil
}

func candidateFor(path, name, root string) (publishtarget.ArtifactCandidate, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("distribution archive is missing", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 {
		return publishtarget.ArtifactCandidate{}, publishFailed("distribution archive is invalid", nil)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("distribution directory is invalid", err)
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return publishtarget.ArtifactCandidate{}, publishFailed("distribution archive is invalid", err)
	}
	if !pathWithin(resolvedRoot, resolvedPath) {
		return publishtarget.ArtifactCandidate{}, publishFailed("distribution archive escapes output_dir", nil)
	}
	return publishtarget.ArtifactCandidate{
		Path:        resolvedPath,
		FileName:    name,
		ContentType: "application/zip",
	}, nil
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

func hasControlCharacters(value string) bool {
	return strings.ContainsAny(value, "\x00\r\n\t")
}

func publishFailed(message string, cause error) error {
	return &publishtarget.PublishError{
		Code:    publishtarget.ErrorPublishFailed,
		Message: message,
		Cause:   cause,
	}
}

func prerequisite(message string) error {
	return &publishtarget.PublishError{
		Code:    publishtarget.ErrorPrerequisiteMissing,
		Message: message,
	}
}

func invalid(message string) error {
	return &publishtarget.PublishError{
		Code:    publishtarget.ErrorInvalidArgument,
		Message: message,
	}
}
