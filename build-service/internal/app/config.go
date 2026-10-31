package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var scpLikePattern = regexp.MustCompile(`^[^@:\s]+@[^:\s]+:.+$`)

func LoadTargets(dir string, resolver buildtarget.PluginResolver) ([]buildtarget.Target, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read targets directory %q: %w", dir, err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("targets directory %q contains no JSON files", dir)
	}

	targets := make([]buildtarget.Target, 0, len(files))
	seen := make(map[string]string, len(files))
	for _, name := range files {
		path := filepath.Join(dir, name)
		target, err := loadTarget(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if previous, exists := seen[target.ID]; exists {
			return nil, fmt.Errorf("%s: target id %q duplicates %s", name, target.ID, previous)
		}
		plugin, err := resolver.Resolve(target.Plugin)
		if err != nil {
			return nil, fmt.Errorf("%s: plugin %q is not registered", name, target.Plugin)
		}
		if err := plugin.Validate(target.Settings); err != nil {
			return nil, fmt.Errorf("%s: plugin settings: %w", name, err)
		}
		seen[target.ID] = name
		targets = append(targets, target)
	}
	return targets, nil
}

func loadTarget(path string) (buildtarget.Target, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return buildtarget.Target{}, fmt.Errorf("read target: %w", err)
	}

	var target buildtarget.Target
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&target); err != nil {
		return buildtarget.Target{}, fmt.Errorf("decode target: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return buildtarget.Target{}, fmt.Errorf("decode target: multiple JSON values")
		}
		return buildtarget.Target{}, fmt.Errorf("decode trailing data: %w", err)
	}
	if err := validateTarget(target); err != nil {
		return buildtarget.Target{}, err
	}
	return target, nil
}

func validateTarget(target buildtarget.Target) error {
	if strings.TrimSpace(target.ID) == "" {
		return fmt.Errorf("id is required")
	}
	if strings.TrimSpace(target.Plugin) == "" {
		return fmt.Errorf("plugin is required")
	}
	if target.Source.Kind != "git" {
		return fmt.Errorf("source.kind must be %q", "git")
	}
	if strings.TrimSpace(target.Source.Ref) == "" {
		return fmt.Errorf("source.ref is required")
	}
	if err := validateRef(target.Source.Ref); err != nil {
		return fmt.Errorf("source.ref: %w", err)
	}
	if err := validateSourceURL(target.Source.URL); err != nil {
		return fmt.Errorf("source.url: %w", err)
	}
	if target.Source.TokenEnv != "" {
		if !envNamePattern.MatchString(target.Source.TokenEnv) {
			return fmt.Errorf("source.token_env must be an environment variable name")
		}
		if strings.TrimSpace(target.Source.Username) == "" {
			return fmt.Errorf("source.username is required when source.token_env is set")
		}
	}
	if isLocalSource(target.Source.URL) && target.Source.TokenEnv != "" {
		return fmt.Errorf("source.token_env is not allowed for a local source")
	}
	if len(target.Settings) == 0 || !json.Valid(target.Settings) {
		return fmt.Errorf("settings must be a valid JSON value")
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(target.Settings, &settings); err != nil {
		return fmt.Errorf("settings must be a JSON object")
	}
	if settings == nil {
		return fmt.Errorf("settings must be a JSON object")
	}
	return nil
}

func validateSourceURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("is required")
	}
	if filepath.IsAbs(raw) {
		info, err := os.Stat(raw)
		if err != nil {
			return fmt.Errorf("local repository %q is not accessible", raw)
		}
		if !info.IsDir() {
			return fmt.Errorf("local repository %q is not a directory", raw)
		}
		return nil
	}
	if scpLikePattern.MatchString(raw) {
		return nil
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("is invalid")
	}
	switch parsed.Scheme {
	case "https":
		if parsed.User != nil {
			return fmt.Errorf("must not contain userinfo")
		}
		if parsed.Host == "" {
			return fmt.Errorf("must include a host")
		}
	case "ssh":
		if parsed.Host == "" {
			return fmt.Errorf("must include a host")
		}
		if parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return fmt.Errorf("must not contain a password")
			}
		}
	case "file":
		if parsed.User != nil {
			return fmt.Errorf("must not contain userinfo")
		}
		if parsed.Host != "" && parsed.Host != "localhost" {
			return fmt.Errorf("must reference the local host")
		}
		path, err := url.PathUnescape(parsed.Path)
		if err != nil || !filepath.IsAbs(path) {
			return fmt.Errorf("must use an absolute path")
		}
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("local repository %q is not accessible", path)
		}
		if !info.IsDir() {
			return fmt.Errorf("local repository %q is not a directory", path)
		}
	default:
		return fmt.Errorf("must be an HTTPS, SSH, absolute local path, or absolute file URL")
	}
	return nil
}

func validateRef(ref string) error {
	if strings.TrimSpace(ref) != ref || strings.HasPrefix(ref, "-") {
		return fmt.Errorf("is invalid")
	}
	if strings.ContainsAny(ref, "\x00\r\n\t ") {
		return fmt.Errorf("contains invalid characters")
	}
	return nil
}

func isLocalSource(raw string) bool {
	return filepath.IsAbs(raw) || strings.HasPrefix(raw, "file://")
}
