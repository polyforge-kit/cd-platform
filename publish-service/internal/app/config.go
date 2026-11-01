package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

var targetIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func LoadTargets(dir string, resolver publishtarget.PluginResolver) ([]publishtarget.Target, error) {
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

	targets := make([]publishtarget.Target, 0, len(files))
	seen := make(map[string]string, len(files))
	for _, name := range files {
		target, err := loadTarget(filepath.Join(dir, name))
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

func loadTarget(path string) (publishtarget.Target, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return publishtarget.Target{}, fmt.Errorf("read target: %w", err)
	}

	var target publishtarget.Target
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&target); err != nil {
		return publishtarget.Target{}, fmt.Errorf("decode target: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return publishtarget.Target{}, fmt.Errorf("decode target: multiple JSON values")
		}
		return publishtarget.Target{}, fmt.Errorf("decode trailing data: %w", err)
	}
	if err := validateTarget(target); err != nil {
		return publishtarget.Target{}, err
	}
	return target, nil
}

func validateTarget(target publishtarget.Target) error {
	if !targetIDPattern.MatchString(target.ID) {
		return fmt.Errorf("id must be 1-64 lowercase alphanumeric or hyphen characters")
	}
	if !targetIDPattern.MatchString(target.Plugin) {
		return fmt.Errorf("plugin must be 1-64 lowercase alphanumeric or hyphen characters")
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

func ValidateTargetID(value string) error {
	if strings.TrimSpace(value) != value || !targetIDPattern.MatchString(value) {
		return fmt.Errorf("target id must be 1-64 lowercase alphanumeric or hyphen characters")
	}
	return nil
}
