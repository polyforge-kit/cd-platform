package secure

import (
	"bytes"
	"strings"
	"testing"
)

func TestWithoutEnv(t *testing.T) {
	env := []string{"KEEP=one", "SECRET=hidden", "EMPTY=", "MALFORMED"}
	filtered := WithoutEnv(env, "SECRET", "EMPTY")
	joined := strings.Join(filtered, "\n")
	if !strings.Contains(joined, "KEEP=one") || !strings.Contains(joined, "MALFORMED") {
		t.Fatalf("filtered env = %v", filtered)
	}
	if strings.Contains(joined, "SECRET=") || strings.Contains(joined, "EMPTY=") {
		t.Fatalf("filtered env retained secret keys: %v", filtered)
	}
}

func TestRedactingWriterAcrossChunks(t *testing.T) {
	const sentinel = "token-sentinel-123456"
	var output bytes.Buffer
	writer := NewRedactingWriter(&output, sentinel)
	for _, chunk := range []string{"before token-", "sentinel-123", "456 after"} {
		if _, err := writer.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(output.String(), sentinel) {
		t.Fatalf("redacted output leaked sentinel: %q", output.String())
	}
}
