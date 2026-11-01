package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProperty1PublishCoreHasNoConcretePluginKnowledge(t *testing.T) {
	root := moduleRoot(t)
	corePackages := []string{
		"internal/app",
		"internal/artifact",
		"internal/jobstore",
		"internal/mcpfacade",
		"internal/publish",
		"internal/publishtarget",
		"internal/secure",
		"internal/sourceartifact",
	}
	forbidden := []string{
		"codesign",
		"notarytool",
		"stapler",
		"developer id",
		"apple",
		"macos-developer-id",
		".app",
		".dmg",
		"app store",
		"google play",
		"web deployment",
	}

	for _, packagePath := range corePackages {
		dir := filepath.Join(root, packagePath)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read core package %s: %v", packagePath, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			content := strings.ToLower(string(data))
			for _, text := range forbidden {
				if strings.Contains(content, text) {
					t.Errorf("platform core file %s contains concrete publish knowledge %q", path, text)
				}
			}
			for _, imported := range imports(t, path) {
				if strings.Contains(imported, "/internal/plugins/") {
					t.Errorf("platform core file %s imports concrete plugin %q", path, imported)
				}
			}
		}
	}

	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		for _, imported := range imports(t, path) {
			if !strings.Contains(imported, "/internal/plugins/") {
				continue
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if filepath.ToSlash(relative) != "cmd/publish-service/main.go" {
				t.Errorf("concrete publish plugins may only be assembled by cmd/publish-service/main.go, got %s", relative)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk publish-service: %v", err)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
}

func imports(t *testing.T, path string) []string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse imports in %s: %v", path, err)
	}
	var result []string
	ast.Inspect(parsed, func(node ast.Node) bool {
		spec, ok := node.(*ast.ImportSpec)
		if ok {
			result = append(result, strings.Trim(spec.Path.Value, `"`))
		}
		return true
	})
	return result
}
