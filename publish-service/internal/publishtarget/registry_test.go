package publishtarget

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"pgregory.net/rapid"
)

type testPlugin struct {
	id string
}

func (p testPlugin) ID() string                   { return p.id }
func (testPlugin) Validate(json.RawMessage) error { return nil }
func (testPlugin) Publish(context.Context, PublishRequest) (ArtifactCandidate, error) {
	return ArtifactCandidate{}, nil
}

func TestRegistryRejectsDuplicatesAndResolves(t *testing.T) {
	registry := NewRegistry()
	first := testPlugin{id: "first"}
	if err := registry.Register(first); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(testPlugin{id: "first"}); err == nil {
		t.Fatal("duplicate registration succeeded")
	}
	got, err := registry.Resolve("first")
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Fatalf("resolved plugin = %#v, want original registration", got)
	}
	if _, err := registry.Resolve("missing"); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("missing plugin error = %v", err)
	}
}

func TestPropertyVersionValidationNeverPanics(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		value := rapid.String().Draw(t, "version")
		err := ValidateVersion(value)
		if err == nil && (len(value) == 0 || len(value) > 64) {
			t.Fatalf("accepted invalid length %d", len(value))
		}
	})
}

func TestIdentifiersAreStrict(t *testing.T) {
	for _, value := range []string{"1.2.3", "2026.11.0-beta.1+build.5"} {
		if err := ValidateVersion(value); err != nil {
			t.Errorf("ValidateVersion(%q): %v", value, err)
		}
	}
	for _, value := range []string{"", "../version", "release/name", "x y"} {
		if err := ValidateVersion(value); err == nil {
			t.Errorf("ValidateVersion(%q) succeeded", value)
		}
	}
	if err := ValidateSHA256("ABC"); err == nil {
		t.Fatal("uppercase short SHA-256 was accepted")
	}
	if err := ValidateJobID("publish-../../escape"); err == nil {
		t.Fatal("path traversal job ID was accepted")
	}
}
