package buildtarget

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

type registryPlugin struct {
	id string
}

func (p registryPlugin) ID() string {
	return p.id
}

func (p registryPlugin) Validate(json.RawMessage) error {
	return nil
}

func (p registryPlugin) Build(context.Context, BuildRequest) (ArtifactCandidate, error) {
	return ArtifactCandidate{}, nil
}

func TestRegistryRegisterResolveAndDuplicate(t *testing.T) {
	registry := NewRegistry()
	first := registryPlugin{id: "zeta"}
	second := registryPlugin{id: "alpha"}
	if err := registry.Register(first); err != nil {
		t.Fatalf("Register(first): %v", err)
	}
	if err := registry.Register(second); err != nil {
		t.Fatalf("Register(second): %v", err)
	}
	if err := registry.Register(registryPlugin{id: "zeta"}); err == nil {
		t.Fatal("Register(duplicate) succeeded")
	}

	resolved, err := registry.Resolve("zeta")
	if err != nil {
		t.Fatalf("Resolve(zeta): %v", err)
	}
	if resolved.ID() != "zeta" {
		t.Fatalf("Resolve(zeta).ID() = %q", resolved.ID())
	}
	if _, err := registry.Resolve("missing"); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("Resolve(missing) error = %v, want ErrPluginNotFound", err)
	}

	var ids []string
	for _, plugin := range registry.All() {
		ids = append(ids, plugin.ID())
	}
	if !reflect.DeepEqual(ids, []string{"alpha", "zeta"}) {
		t.Fatalf("All() ids = %v, want sorted ids", ids)
	}
}

func TestRegistryRejectsInvalidPlugin(t *testing.T) {
	tests := []struct {
		name   string
		plugin Plugin
	}{
		{name: "nil"},
		{name: "empty id", plugin: registryPlugin{}},
		{name: "whitespace id", plugin: registryPlugin{id: "  "}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := NewRegistry().Register(test.plugin); err == nil {
				t.Fatal("Register succeeded")
			}
		})
	}
}
