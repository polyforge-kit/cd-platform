package macoselectron

import (
	"bytes"
	"context"
	"debug/macho"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
	"github.com/xt-line/polyforge-kit/build-service/internal/secure"
)

const (
	PluginID            = "macos-electron"
	requiredNodeVersion = "v24.19.0"
	requiredNPMVersion  = "11.17.0"
)

var credentialEnv = []string{
	"NPM_TOKEN",
	"NODE_AUTH_TOKEN",
	"CSC_LINK",
	"CSC_NAME",
	"CSC_KEY_PASSWORD",
	"CSC_IDENTITY_AUTO_DISCOVERY",
	"APPLE_ID",
	"APPLE_APP_SPECIFIC_PASSWORD",
	"APPLE_TEAM_ID",
	"APPLE_API_KEY",
	"APPLE_API_KEY_ID",
	"APPLE_API_ISSUER",
	"APPLE_KEYCHAIN",
	"APPLE_KEYCHAIN_PROFILE",
	"GH_TOKEN",
	"GITHUB_TOKEN",
}

type Settings struct {
	ProjectDir   string `json:"project_dir"`
	OutputDir    string `json:"output_dir"`
	ArtifactName string `json:"artifact_name"`
}

type Plugin struct {
	lookPath func(string) (string, error)
	run      commandRunner
}

type commandRunner func(
	ctx context.Context,
	name string,
	args []string,
	dir string,
	env []string,
	stdout io.Writer,
	stderr io.Writer,
) error

func New() *Plugin {
	return &Plugin{lookPath: exec.LookPath, run: runCommand}
}

func (p *Plugin) ID() string {
	return PluginID
}

func (p *Plugin) Validate(raw json.RawMessage) error {
	_, err := parseSettings(raw)
	return err
}

func (p *Plugin) CheckPrerequisites(ctx context.Context) error {
	for _, executable := range []string{"node", "npm", "ditto", "plutil"} {
		if _, err := p.lookPath(executable); err != nil {
			return &buildtarget.BuildError{
				Code:    buildtarget.ErrorPrerequisiteMissing,
				Message: executable + " executable is not available",
				Cause:   err,
			}
		}
	}
	if err := checkVersion(ctx, "node", requiredNodeVersion); err != nil {
		return err
	}
	if err := checkVersion(ctx, "npm", requiredNPMVersion); err != nil {
		return err
	}
	return nil
}

func (p *Plugin) Build(ctx context.Context, req buildtarget.BuildRequest) (buildtarget.ArtifactCandidate, error) {
	if req.Workspace == "" {
		return buildtarget.ArtifactCandidate{}, invalid("workspace is required")
	}
	if req.Env == nil {
		return buildtarget.ArtifactCandidate{}, invalid("build environment is required")
	}
	if req.Log == nil {
		req.Log = io.Discard
	}
	settings, err := parseSettings(req.Settings)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, err
	}

	workspace, err := filepath.Abs(req.Workspace)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, invalid("workspace path is invalid")
	}
	repo := filepath.Join(workspace, "repo")
	projectDir, err := existingDirectoryWithin(repo, settings.ProjectDir, true)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, invalid("project_dir is outside the repository or does not exist")
	}
	for _, name := range []string{"package.json", "package-lock.json"} {
		info, statErr := os.Stat(filepath.Join(projectDir, name))
		if statErr != nil || !info.Mode().IsRegular() {
			return buildtarget.ArtifactCandidate{}, invalid(name + " is required in project_dir")
		}
	}

	outputDir, err := cleanContainedPath(projectDir, settings.OutputDir, false)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, invalid("output_dir is outside the project directory")
	}
	if err := rejectSymlinkComponents(projectDir, settings.OutputDir); err != nil {
		return buildtarget.ArtifactCandidate{}, invalid("output_dir must not traverse symlinks")
	}
	env := electronEnvironment(req.Env)

	fmt.Fprintln(req.Log, "$ npm ci --no-audit --no-fund")
	if err := p.execute(
		ctx,
		"npm",
		[]string{"ci", "--no-audit", "--no-fund"},
		projectDir,
		env,
		req.Log,
		req.Log,
	); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "npm ci failed",
			Cause:   err,
		}
	}

	builder, err := existingExecutableWithin(filepath.Join(projectDir, "node_modules", ".bin"), "electron-builder", projectDir)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorPrerequisiteMissing,
			Message: "project-local electron-builder is not available",
			Cause:   err,
		}
	}
	if err := rejectSymlinkComponents(projectDir, settings.OutputDir); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "configured output directory became unsafe during dependency installation",
			Cause:   err,
		}
	}
	if err := os.RemoveAll(outputDir); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "could not clear the configured output directory",
			Cause:   err,
		}
	}

	fmt.Fprintf(req.Log, "$ %s --mac dir --arm64 --publish never --config.directories.output=%s\n", builder, outputDir)
	if err := p.execute(
		ctx,
		builder,
		[]string{
			"--mac", "dir",
			"--arm64",
			"--publish", "never",
			"--config.directories.output=" + outputDir,
		},
		projectDir,
		env,
		req.Log,
		req.Log,
	); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "electron-builder failed",
			Cause:   err,
		}
	}

	appPath, err := findUniqueAppBundle(outputDir, settings.ArtifactName)
	if err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "electron-builder did not produce exactly one configured app bundle",
			Cause:   err,
		}
	}
	if err := validateAppBundle(ctx, appPath); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "Electron app bundle structure is invalid",
			Cause:   err,
		}
	}

	buildRoot, err := createContainedDirectory(workspace, ".build")
	if err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "could not create the temporary artifact directory",
			Cause:   err,
		}
	}
	archiveName := strings.TrimSuffix(settings.ArtifactName, ".app") + "-macos.zip"
	archivePath := filepath.Join(buildRoot, archiveName)
	_ = os.Remove(archivePath)
	fmt.Fprintf(req.Log, "$ ditto -c -k --keepParent %s %s\n", settings.ArtifactName, archiveName)
	if err := p.execute(
		ctx,
		"ditto",
		[]string{"-c", "-k", "--keepParent", appPath, archivePath},
		"",
		env,
		req.Log,
		req.Log,
	); err != nil {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "ditto failed to archive the app bundle",
			Cause:   err,
		}
	}
	archiveInfo, err := os.Stat(archivePath)
	if err != nil || !archiveInfo.Mode().IsRegular() || archiveInfo.Size() == 0 {
		return buildtarget.ArtifactCandidate{}, &buildtarget.BuildError{
			Code:    buildtarget.ErrorBuildFailed,
			Message: "ditto did not produce a valid zip archive",
		}
	}
	return buildtarget.ArtifactCandidate{
		Path:        archivePath,
		FileName:    archiveName,
		ContentType: "application/zip",
	}, nil
}

func (p *Plugin) execute(
	ctx context.Context,
	name string,
	args []string,
	dir string,
	env []string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	run := p.run
	if run == nil {
		run = runCommand
	}
	return run(ctx, name, args, dir, env, stdout, stderr)
}

func runCommand(
	ctx context.Context,
	name string,
	args []string,
	dir string,
	env []string,
	stdout io.Writer,
	stderr io.Writer,
) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	command.Env = env
	command.Stdout = stdout
	command.Stderr = stderr
	return command.Run()
}

func parseSettings(raw json.RawMessage) (Settings, error) {
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, invalid("settings must match the macos-electron build schema")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Settings{}, invalid("settings must contain exactly one JSON object")
	}
	if err := validateSettings(settings); err != nil {
		return Settings{}, invalid(err.Error())
	}
	return settings, nil
}

func validateSettings(settings Settings) error {
	if err := validateRelativePath("project_dir", settings.ProjectDir, true); err != nil {
		return err
	}
	if err := validateRelativePath("output_dir", settings.OutputDir, false); err != nil {
		return err
	}
	if strings.TrimSpace(settings.ArtifactName) == "" ||
		filepath.Base(settings.ArtifactName) != settings.ArtifactName ||
		strings.HasPrefix(settings.ArtifactName, "-") ||
		!strings.HasSuffix(settings.ArtifactName, ".app") {
		return fmt.Errorf("artifact_name must be a simple .app bundle name")
	}
	if strings.ContainsAny(settings.ArtifactName, "\x00\r\n") {
		return fmt.Errorf("artifact_name contains invalid characters")
	}
	return nil
}

func validateRelativePath(field, value string, allowRoot bool) error {
	if value == "" || filepath.IsAbs(value) {
		return fmt.Errorf("%s must be a relative path", field)
	}
	if strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("%s contains invalid characters", field)
	}
	cleaned := filepath.Clean(value)
	if cleaned == "." && allowRoot {
		return nil
	}
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s must stay inside the workspace", field)
	}
	return nil
}

func cleanContainedPath(root, relative string, allowRoot bool) (string, error) {
	if err := validateRelativePath("path", relative, allowRoot); err != nil {
		return "", err
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(absoluteRoot, filepath.Clean(relative))
	if !pathWithin(absoluteRoot, candidate) {
		return "", fmt.Errorf("path is outside root")
	}
	return candidate, nil
}

func existingDirectoryWithin(root, relative string, allowRoot bool) (string, error) {
	candidate, err := cleanContainedPath(root, relative, allowRoot)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolvedCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if !pathWithin(resolvedRoot, resolvedCandidate) {
		return "", fmt.Errorf("path escapes root through a symlink")
	}
	info, err := os.Stat(resolvedCandidate)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("path is not a directory")
	}
	return resolvedCandidate, nil
}

func existingExecutableWithin(binDir, name, root string) (string, error) {
	candidate, err := filepath.EvalSymlinks(filepath.Join(binDir, name))
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if !pathWithin(resolvedRoot, candidate) {
		return "", fmt.Errorf("executable escapes project directory")
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("executable is missing or not executable")
	}
	return candidate, nil
}

func createContainedDirectory(root, relative string) (string, error) {
	candidate, err := cleanContainedPath(root, relative, false)
	if err != nil {
		return "", err
	}
	if err := rejectSymlinkComponents(root, relative); err != nil {
		return "", err
	}
	if err := os.MkdirAll(candidate, 0o700); err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolvedCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if !pathWithin(resolvedRoot, resolvedCandidate) {
		return "", fmt.Errorf("directory escapes root through a symlink")
	}
	info, err := os.Stat(resolvedCandidate)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("path is not a directory")
	}
	return resolvedCandidate, nil
}

func rejectSymlinkComponents(root, relative string) error {
	current := root
	for _, component := range strings.Split(filepath.Clean(relative), string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path component %q is a symlink", component)
		}
	}
	return nil
}

func findUniqueAppBundle(outputDir, artifactName string) (string, error) {
	resolvedOutput, err := filepath.EvalSymlinks(outputDir)
	if err != nil {
		return "", err
	}
	var candidates []string
	err = filepath.WalkDir(resolvedOutput, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() || entry.Name() != artifactName {
			return nil
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if !pathWithin(resolvedOutput, resolved) {
			return fmt.Errorf("app bundle escapes output directory")
		}
		candidates = append(candidates, resolved)
		return filepath.SkipDir
	})
	if err != nil {
		return "", err
	}
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("no matching app bundle")
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("multiple matching app bundles")
	}
}

func validateAppBundle(ctx context.Context, appPath string) error {
	contents := filepath.Join(appPath, "Contents")
	plistPath := filepath.Join(contents, "Info.plist")
	if info, err := os.Stat(plistPath); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("Info.plist is missing")
	}
	if output, err := exec.CommandContext(ctx, "plutil", "-lint", plistPath).CombinedOutput(); err != nil {
		return fmt.Errorf("Info.plist is invalid: %s", strings.TrimSpace(string(output)))
	}

	executableCommand := exec.CommandContext(
		ctx,
		"plutil",
		"-extract", "CFBundleExecutable", "raw", "-o", "-", plistPath,
	)
	output, err := executableCommand.Output()
	if err != nil {
		return fmt.Errorf("CFBundleExecutable is missing")
	}
	executableName := strings.TrimSpace(string(output))
	if executableName == "" || filepath.Base(executableName) != executableName {
		return fmt.Errorf("CFBundleExecutable is invalid")
	}
	executablePath := filepath.Join(contents, "MacOS", executableName)
	info, err := os.Stat(executablePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("bundle executable is missing or not executable")
	}
	if err := requireARM64MachO(executablePath, macho.TypeExec); err != nil {
		return fmt.Errorf("bundle executable is invalid: %w", err)
	}

	frameworkDir := filepath.Join(contents, "Frameworks", "Electron Framework.framework")
	frameworkInfo, err := os.Stat(frameworkDir)
	if err != nil || !frameworkInfo.IsDir() {
		return fmt.Errorf("Electron Framework.framework is missing")
	}
	frameworkBinary := filepath.Join(frameworkDir, "Versions", "Current", "Electron Framework")
	if _, err := os.Stat(frameworkBinary); err != nil {
		frameworkBinary = filepath.Join(frameworkDir, "Electron Framework")
	}
	if err := requireARM64MachO(frameworkBinary, 0); err != nil {
		return fmt.Errorf("Electron Framework binary is invalid: %w", err)
	}
	return nil
}

func requireARM64MachO(path string, requiredType macho.Type) error {
	if fatFile, err := macho.OpenFat(path); err == nil {
		defer fatFile.Close()
		for _, arch := range fatFile.Arches {
			if arch.Cpu == macho.CpuArm64 && (requiredType == 0 || arch.Type == requiredType) {
				return nil
			}
		}
		return fmt.Errorf("universal Mach-O does not contain the required arm64 architecture")
	}
	binary, err := macho.Open(path)
	if err != nil {
		return fmt.Errorf("not a Mach-O file")
	}
	defer binary.Close()
	if binary.Cpu != macho.CpuArm64 {
		return fmt.Errorf("Mach-O is not arm64")
	}
	if requiredType != 0 && binary.Type != requiredType {
		return fmt.Errorf("Mach-O type is %v, want %v", binary.Type, requiredType)
	}
	return nil
}

func electronEnvironment(env []string) []string {
	filtered := secure.WithoutEnv(env, credentialEnv...)
	return append(filtered, "CSC_IDENTITY_AUTO_DISCOVERY=false")
}

func checkVersion(ctx context.Context, executable, expected string) error {
	output, err := exec.CommandContext(ctx, executable, "--version").Output()
	if err != nil {
		return &buildtarget.BuildError{
			Code:    buildtarget.ErrorPrerequisiteMissing,
			Message: executable + " version cannot be read",
			Cause:   err,
		}
	}
	actual := strings.TrimSpace(string(output))
	if actual != expected {
		return &buildtarget.BuildError{
			Code:    buildtarget.ErrorPrerequisiteMissing,
			Message: fmt.Sprintf("%s version is %s, required %s", executable, actual, expected),
		}
	}
	return nil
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

func invalid(message string) error {
	return &buildtarget.BuildError{
		Code:    buildtarget.ErrorInvalidArgument,
		Message: message,
	}
}
