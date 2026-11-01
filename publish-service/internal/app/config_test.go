package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyforge-kit/cd-platform/publish-service/internal/publishtarget"
)

type configPlugin struct {
	id            string
	validationErr error
}

func (p configPlugin) ID() string {
	return p.id
}

func (p configPlugin) Validate(json.RawMessage) error {
	return p.validationErr
}

func (configPlugin) Publish(context.Context, publishtarget.PublishRequest) (publishtarget.ArtifactCandidate, error) {
	return publishtarget.ArtifactCandidate{}, nil
}

func TestLoadTargetsValidatesAndKeepsSettingsOpaque(t *testing.T) {
	dir := t.TempDir()
	writeTargetFile(t, dir, "target.json", validTargetJSON("desktop", "test-plugin"))

	registry := publishtarget.NewRegistry()
	if err := registry.Register(configPlugin{id: "test-plugin"}); err != nil {
		t.Fatal(err)
	}
	targets, err := LoadTargets(dir, registry)
	if err != nil {
		t.Fatalf("LoadTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "desktop" {
		t.Fatalf("targets = %+v", targets)
	}
	var settings map[string]bool
	if err := json.Unmarshal(targets[0].Settings, &settings); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if !settings["opaque"] {
		t.Fatalf("settings = %s", targets[0].Settings)
	}
}

func TestLoadTargetsRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "unknown top-level field",
			content: `{"id":"desktop","plugin":"test-plugin","settings":{},"secret":"do-not-accept"}`,
			wantErr: "unknown field",
		},
		{
			name:    "null settings",
			content: `{"id":"desktop","plugin":"test-plugin","settings":null}`,
			wantErr: "settings must be a JSON object",
		},
		{
			name:    "non-object settings",
			content: `{"id":"desktop","plugin":"test-plugin","settings":[]}`,
			wantErr: "settings must be a JSON object",
		},
		{
			name:    "invalid id",
			content: `{"id":"Desktop/Target","plugin":"test-plugin","settings":{}}`,
			wantErr: "id must be",
		},
		{
			name:    "invalid plugin id",
			content: `{"id":"desktop","plugin":"Test.Plugin","settings":{}}`,
			wantErr: "plugin must be",
		},
		{
			name:    "multiple JSON values",
			content: `{"id":"desktop","plugin":"test-plugin","settings":{}} {}`,
			wantErr: "multiple JSON values",
		},
		{
			name:    "unknown plugin",
			content: `{"id":"desktop","plugin":"missing-plugin","settings":{}}`,
			wantErr: `plugin "missing-plugin" is not registered`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTargetFile(t, dir, "target.json", test.content)
			registry := publishtarget.NewRegistry()
			if err := registry.Register(configPlugin{id: "test-plugin"}); err != nil {
				t.Fatal(err)
			}

			_, err := LoadTargets(dir, registry)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("LoadTargets error = %v, want substring %q", err, test.wantErr)
			}
			if !strings.Contains(err.Error(), "target.json:") {
				t.Fatalf("error does not identify filename: %v", err)
			}
		})
	}
}

func TestLoadTargetsRejectsDuplicateIDsAndPluginValidationFailure(t *testing.T) {
	t.Run("duplicate id", func(t *testing.T) {
		dir := t.TempDir()
		writeTargetFile(t, dir, "a.json", validTargetJSON("duplicate", "test-plugin"))
		writeTargetFile(t, dir, "b.json", validTargetJSON("duplicate", "test-plugin"))

		registry := publishtarget.NewRegistry()
		if err := registry.Register(configPlugin{id: "test-plugin"}); err != nil {
			t.Fatal(err)
		}
		_, err := LoadTargets(dir, registry)
		if err == nil || !strings.Contains(err.Error(), `target id "duplicate" duplicates`) {
			t.Fatalf("LoadTargets error = %v", err)
		}
	})

	t.Run("plugin validation", func(t *testing.T) {
		dir := t.TempDir()
		writeTargetFile(t, dir, "target.json", validTargetJSON("desktop", "test-plugin"))
		registry := publishtarget.NewRegistry()
		if err := registry.Register(configPlugin{
			id:            "test-plugin",
			validationErr: fmt.Errorf("settings are invalid"),
		}); err != nil {
			t.Fatal(err)
		}
		_, err := LoadTargets(dir, registry)
		if err == nil || !strings.Contains(err.Error(), "plugin settings: settings are invalid") {
			t.Fatalf("LoadTargets error = %v", err)
		}
	})
}

func TestLoadTargetsRejectsEmptyDirectories(t *testing.T) {
	_, err := LoadTargets(t.TempDir(), publishtarget.NewRegistry())
	if err == nil || !strings.Contains(err.Error(), "contains no JSON files") {
		t.Fatalf("LoadTargets error = %v", err)
	}
}

func validTargetJSON(id, plugin string) string {
	return fmt.Sprintf(`{
		"id": %q,
		"plugin": %q,
		"settings": {"opaque": true}
	}`, id, plugin)
}

func writeTargetFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
		t.Fatalf("write target file: %v", err)
	}
}
