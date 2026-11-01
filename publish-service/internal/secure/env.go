package secure

import (
	"bytes"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var sensitiveMarkers = []string{
	"TOKEN",
	"SECRET",
	"PASSWORD",
	"PASSWD",
	"API_KEY",
	"APIKEY",
	"PRIVATE",
	"CREDENTIAL",
	"CERT",
	"AUTH",
	"SESSION",
	"GITLAB",
	"GIT_",
	"NPM",
	"GH_",
}

// Environment returns a minimal child-process environment. Extra names are
// explicit non-secret references declared by a plugin.
func Environment(env []string, extraNames ...string) []string {
	allowed := map[string]struct{}{
		"HOME":    {},
		"PATH":    {},
		"TMPDIR":  {},
		"LANG":    {},
		"LC_ALL":  {},
		"USER":    {},
		"LOGNAME": {},
		"SHELL":   {},
		"TZ":      {},
	}
	extra := make(map[string]struct{}, len(extraNames))
	for _, name := range extraNames {
		if !ValidEnvironmentName(name) {
			continue
		}
		allowed[name] = struct{}{}
		extra[name] = struct{}{}
	}

	result := make([]string, 0, len(allowed))
	for _, item := range env {
		name, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if _, ok := allowed[name]; !ok {
			continue
		}
		if _, explicitlyAllowed := extra[name]; !explicitlyAllowed && IsSensitiveName(name) {
			continue
		}
		if IsSensitiveName(name) {
			continue
		}
		result = append(result, item)
	}
	return result
}

func ValidEnvironmentName(name string) bool {
	return envNamePattern.MatchString(name)
}

func Value(env []string, name string) string {
	prefix := name + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}

func IsSensitiveName(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range sensitiveMarkers {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func SensitiveValues(env []string) []string {
	var values []string
	for _, item := range env {
		name, value, ok := strings.Cut(item, "=")
		if !ok || value == "" || !IsSensitiveName(name) {
			continue
		}
		values = append(values, value)
	}
	return uniqueNonEmpty(values...)
}

func Redact(value string, secrets ...string) string {
	for _, secret := range sortedSecrets(secrets) {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	return value
}

type RedactingWriter struct {
	target  interface{ Write([]byte) (int, error) }
	secrets []string
	pending []byte
	mu      sync.Mutex
}

func NewRedactingWriter(target interface{ Write([]byte) (int, error) }, secrets ...string) *RedactingWriter {
	return &RedactingWriter{
		target:  target,
		secrets: sortedSecrets(secrets),
	}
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
	safe, pending := splitSafePrefix(w.pending, w.secrets)
	if len(safe) == 0 {
		return len(p), nil
	}
	if err := w.writeSanitized(safe); err != nil {
		return 0, err
	}
	w.pending = append(w.pending[:0], pending...)
	return len(p), nil
}

func (w *RedactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	if err := w.writeSanitized(w.pending); err != nil {
		return err
	}
	w.pending = nil
	return nil
}

func (w *RedactingWriter) writeSanitized(data []byte) error {
	sanitized := bytes.Clone(data)
	for _, secret := range w.secrets {
		sanitized = bytes.ReplaceAll(sanitized, []byte(secret), []byte("[REDACTED]"))
	}
	_, err := w.target.Write(sanitized)
	return err
}

func splitSafePrefix(data []byte, secrets []string) (safe, pending []byte) {
	for index := 0; index < len(data); {
		remaining := data[index:]
		partial := false
		matchedLength := 0
		for _, secret := range secrets {
			value := []byte(secret)
			if len(remaining) < len(value) && bytes.HasPrefix(value, remaining) {
				partial = true
				break
			}
			if len(value) > matchedLength && bytes.HasPrefix(remaining, value) {
				matchedLength = len(value)
			}
		}
		if partial {
			return data[:index], data[index:]
		}
		if matchedLength > 0 {
			index += matchedLength
			continue
		}
		index++
	}
	return data, nil
}

func sortedSecrets(secrets []string) []string {
	filtered := uniqueNonEmpty(secrets...)
	sort.Slice(filtered, func(i, j int) bool {
		return len(filtered[i]) > len(filtered[j])
	})
	return filtered
}

func uniqueNonEmpty(values ...string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
