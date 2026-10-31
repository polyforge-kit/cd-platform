package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xt-line/polyforge-kit/build-service/internal/buildtarget"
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

func (p configPlugin) Build(context.Context, buildtarget.BuildRequest) (buildtarget.ArtifactCandidate, error) {
	return buildtarget.ArtifactCandidate{}, nil
}

func TestLoadTargetsValidatesAndKeepsSettingsOpaque(t *testing.T) {
	dir := t.TempDir()
	repository := t.TempDir()
	writeTargetFile(t, dir, "desktop.json", validTargetJSON(repository, "desktop", "test.plugin"))

	plugin := configPlugin{id: "test.plugin"}
	registry := buildtarget.NewRegistry()
	if err := registry.Register(plugin); err != nil {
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
		files   map[string]string
		wantErr string
	}{
		{
			name: "unknown top-level field",
			files: map[string]string{"target.json": `{
				"id":"desktop","plugin":"test.plugin","settings":{},
				"source":{"kind":"git","url":"%s","ref":"main"},"secret":"must-not-be-accepted"
			}`},
			wantErr: "unknown field",
		},
		{
			name: "null settings",
			files: map[string]string{"target.json": `{
				"id":"desktop","plugin":"test.plugin","settings":null,
				"source":{"kind":"git","url":"%s","ref":"main"}
			}`},
			wantErr: "settings must be a JSON object",
		},
		{
			name: "encoded token field",
			files: map[string]string{"target.json": `{
				"id":"desktop","plugin":"test.plugin","settings":{},
				"source":{"kind":"git","url":"%s","ref":"main","token":"secret"}
			}`},
			wantErr: "unknown field",
		},
		{
			name: "url userinfo",
			files: map[string]string{"target.json": `{
				"id":"desktop","plugin":"test.plugin","settings":{},
				"source":{"kind":"git","url":"https://user:secret@example.com/group/repo.git","ref":"main"}
			}`},
			wantErr: "must not contain userinfo",
		},
		{
			name: "unknown plugin",
			files: map[string]string{"target.json": `{
				"id":"desktop","plugin":"missing.plugin","settings":{},
				"source":{"kind":"git","url":"%s","ref":"main"}
			}`},
			wantErr: `plugin "missing.plugin" is not registered`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			repository := t.TempDir()
			for name, contents := range test.files {
				if strings.Contains(contents, "%s") {
					contents = fmt.Sprintf(contents, repository)
				}
				writeTargetFile(t, dir, name, contents)
			}
			registry := buildtarget.NewRegistry()
			if err := registry.Register(configPlugin{id: "test.plugin"}); err != nil {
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

func TestLoadTargetsRejectsDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	repository := t.TempDir()
	writeTargetFile(t, dir, "a.json", validTargetJSON(repository, "duplicate", "test.plugin"))
	writeTargetFile(t, dir, "b.json", validTargetJSON(repository, "duplicate", "test.plugin"))

	registry := buildtarget.NewRegistry()
	if err := registry.Register(configPlugin{id: "test.plugin"}); err != nil {
		t.Fatal(err)
	}
	_, err := LoadTargets(dir, registry)
	if err == nil || !strings.Contains(err.Error(), `target id "duplicate" duplicates`) {
		t.Fatalf("LoadTargets error = %v", err)
	}
}

func TestLoadTargetsPropagatesPluginValidation(t *testing.T) {
	dir := t.TempDir()
	writeTargetFile(t, dir, "target.json", validTargetJSON(t.TempDir(), "desktop", "test.plugin"))
	registry := buildtarget.NewRegistry()
	if err := registry.Register(configPlugin{
		id:            "test.plugin",
		validationErr: fmt.Errorf("invalid opaque settings"),
	}); err != nil {
		t.Fatal(err)
	}
	_, err := LoadTargets(dir, registry)
	if err == nil || !strings.Contains(err.Error(), "plugin settings: invalid opaque settings") {
		t.Fatalf("LoadTargets error = %v", err)
	}
}

func validTargetJSON(repository, id, plugin string) string {
	return fmt.Sprintf(`{
		"id": %q,
		"plugin": %q,
		"source": {"kind":"git","url":%q,"ref":"main"},
		"settings": {"opaque": true}
	}`, id, plugin, repository)
}

func writeTargetFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
		t.Fatalf("write target file: %v", err)
	}
}
