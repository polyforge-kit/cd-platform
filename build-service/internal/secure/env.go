package secure

import (
	"bytes"
	"sort"
	"strings"
	"sync"
)

func WithoutEnv(env []string, names ...string) []string {
	blocked := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name != "" {
			blocked[name] = struct{}{}
		}
	}

	result := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			result = append(result, entry)
			continue
		}
		if _, drop := blocked[key]; drop {
			continue
		}
		result = append(result, entry)
	}
	return result
}

type RedactingWriter struct {
	target interface {
		Write([]byte) (int, error)
	}
	secrets []string
	pending []byte
	mu      sync.Mutex
}

func NewRedactingWriter(target interface {
	Write([]byte) (int, error)
}, secrets ...string) *RedactingWriter {
	filtered := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret != "" {
			filtered = append(filtered, secret)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		return len(filtered[i]) > len(filtered[j])
	})
	return &RedactingWriter{target: target, secrets: filtered}
}

func (w *RedactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.secrets) == 0 {
		if _, err := w.target.Write(p); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	w.pending = append(w.pending, p...)
	cut := safeWritePrefix(w.pending, w.secrets)
	if cut == 0 {
		return len(p), nil
	}

	sanitized := bytes.Clone(w.pending[:cut])
	for _, secret := range w.secrets {
		sanitized = bytes.ReplaceAll(sanitized, []byte(secret), []byte("[REDACTED]"))
	}
	if _, err := w.target.Write(sanitized); err != nil {
		return 0, err
	}
	w.pending = append(w.pending[:0], w.pending[cut:]...)
	return len(p), nil
}

func (w *RedactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	sanitized := bytes.Clone(w.pending)
	for _, secret := range w.secrets {
		sanitized = bytes.ReplaceAll(sanitized, []byte(secret), []byte("[REDACTED]"))
	}
	if _, err := w.target.Write(sanitized); err != nil {
		return err
	}
	w.pending = nil
	return nil
}

// safeWritePrefix retains only a trailing fragment that could become a secret
// when the next write arrives. A secret split across writes therefore cannot
// bypass redaction.
func safeWritePrefix(data []byte, secrets []string) int {
	maximum := 0
	for _, secret := range secrets {
		if len(secret)-1 > maximum {
			maximum = len(secret) - 1
		}
	}
	if maximum > len(data) {
		maximum = len(data)
	}
	for suffixLength := maximum; suffixLength > 0; suffixLength-- {
		suffix := data[len(data)-suffixLength:]
		for _, secret := range secrets {
			if suffixLength < len(secret) && bytes.HasPrefix([]byte(secret), suffix) {
				return len(data) - suffixLength
			}
		}
	}
	return len(data)
}
