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

const concretePluginImportPrefix = "github.com/xt-line/polyforge-kit/build-service/internal/plugins/"

// TestProperty1PlatformCoreHasNoConcretePluginKnowledge makes the extension
// boundary a machine-checked invariant instead of an architectural convention.
func TestProperty1PlatformCoreHasNoConcretePluginKnowledge(t *testing.T) {
	root := buildServiceRoot(t)
	corePackages := []string{
		"internal/app",
		"internal/artifact",
		"internal/build",
		"internal/buildtarget",
		"internal/jobstore",
		"internal/mcpfacade",
		"internal/secure",
		"internal/source",
	}
	forbiddenText := []string{
		"electron-builder",
		"electron framework",
		"gradle",
		"macos-electron",
		"npm ci",
		"xcodebuild",
		".xcodeproj",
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
			for _, forbidden := range forbiddenText {
				if strings.Contains(content, forbidden) {
					t.Errorf("platform core file %s contains concrete platform knowledge %q", path, forbidden)
				}
			}
			for _, imported := range importsInFile(t, path) {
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
		imports := importsInFile(t, path)
		for _, imported := range imports {
			if !strings.HasPrefix(imported, concretePluginImportPrefix) {
				continue
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if filepath.ToSlash(relative) != "cmd/build-service/main.go" {
				t.Errorf("concrete build plugins may only be assembled by cmd/build-service/main.go, got %s", relative)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk build-service: %v", err)
	}
}

func buildServiceRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
}

func importsInFile(t *testing.T, path string) []string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse imports in %s: %v", path, err)
	}
	var imports []string
	ast.Inspect(parsed, func(node ast.Node) bool {
		importSpec, ok := node.(*ast.ImportSpec)
		if ok {
			imports = append(imports, strings.Trim(importSpec.Path.Value, `"`))
		}
		return true
	})
	return imports
}
