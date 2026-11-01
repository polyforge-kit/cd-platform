package secure

import (
	"bytes"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestEnvironmentUsesAllowlistAndRemovesSensitiveValues(t *testing.T) {
	env := []string{
		"HOME=/Users/test",
		"PATH=/usr/bin:/bin",
		"APPLE_API_KEY=do-not-pass",
		"GITLAB_TOKEN=do-not-pass",
		"NPM_TOKEN=do-not-pass",
		"PUBLISH_CODESIGN_IDENTITY=Developer ID Application: Example",
		"PUBLISH_NOTARY_KEYCHAIN_PROFILE=polyforge-notary",
	}
	got := Environment(env, "PUBLISH_CODESIGN_IDENTITY", "PUBLISH_NOTARY_KEYCHAIN_PROFILE")
	joined := strings.Join(got, "\n")
	for _, forbidden := range []string{"APPLE_API_KEY=", "GITLAB_TOKEN=", "NPM_TOKEN="} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("child environment contains %s: %v", forbidden, got)
		}
	}
	if !strings.Contains(joined, "PUBLISH_CODESIGN_IDENTITY=") ||
		!strings.Contains(joined, "PUBLISH_NOTARY_KEYCHAIN_PROFILE=") {
		t.Fatalf("child environment is missing declared references: %v", got)
	}
}

func TestRedactingWriterHandlesBoundarySplits(t *testing.T) {
	const secret = "sentinel-secret-value"
	var output bytes.Buffer
	writer := NewRedactingWriter(&output, secret)
	for _, part := range []string{"sentinel-", "secret-", "value sentinel-", "secret-value"} {
		if _, err := writer.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), secret) {
		t.Fatalf("redacted output contains secret: %q", output.String())
	}
	if got := strings.Count(output.String(), "[REDACTED]"); got != 2 {
		t.Fatalf("redaction count = %d, output=%q", got, output.String())
	}
}

func TestPropertyRedactionNeverEmitsGeneratedSecret(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		secret := rapid.StringMatching(`[A-Za-z0-9_-]{8,40}`).Draw(t, "secret")
		prefix := rapid.String().Draw(t, "prefix")
		suffix := rapid.String().Draw(t, "suffix")
		payload := prefix + secret + suffix

		var output bytes.Buffer
		writer := NewRedactingWriter(&output, secret)
		split := rapid.IntRange(0, len(payload)).Draw(t, "split")
		if _, err := writer.Write([]byte(payload[:split])); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(payload[split:])); err != nil {
			t.Fatal(err)
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), secret) {
			t.Fatalf("secret leaked after redaction: %q", output.String())
		}
	})
}
