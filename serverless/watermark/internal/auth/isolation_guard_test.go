package auth

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStandaloneModuleIsolation proves that serverless/watermark has ZERO compile-time
// dependency on server/ or any parent module, and zero local replace directives.
func TestStandaloneModuleIsolation(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)

	modRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
	goModBytes, err := os.ReadFile(filepath.Join(modRoot, "go.mod"))
	require.NoError(t, err)
	goMod := string(goModBytes)

	assert.Contains(t, goMod, "module github.com/QuentinRegnier/numan-backend/serverless/watermark")
	assert.NotContains(t, goMod, "replace ", "standalone watermark module must never use replace directives")
	assert.NotContains(t, goMod, "numan-backend/server/", "standalone watermark module must never depend on server/")
	assert.NotContains(t, goMod, "numan-backend/server ", "standalone watermark module must never depend on server/")

	fset := token.NewFileSet()
	err = filepath.WalkDir(modRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		parsed, errParse := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		require.NoError(t, errParse)
		for _, imp := range parsed.Imports {
			importPath := strings.Trim(imp.Path.Value, `"`)
			assert.False(t, importPath == "github.com/QuentinRegnier/numan-backend/server" || strings.HasPrefix(importPath, "github.com/QuentinRegnier/numan-backend/server/"),
				"file %s must not import server package %s", path, importPath)
			assert.False(t, strings.HasPrefix(importPath, "github.com/QuentinRegnier/numan-backend/internal/"),
				"file %s must not import legacy root internal package %s", path, importPath)
		}
		return nil
	})
	require.NoError(t, err)
}
