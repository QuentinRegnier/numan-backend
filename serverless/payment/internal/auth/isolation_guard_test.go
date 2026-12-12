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
)

// TestStandaloneModuleIsolation proves that serverless/payment has ZERO compile-time
// dependency on server/, any database/cache/storage/web-framework SDK, or local replace directives.
func TestStandaloneModuleIsolation(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate caller path")
	}

	modRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
	goModBytes, err := os.ReadFile(filepath.Join(modRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	goMod := string(goModBytes)

	if !strings.Contains(goMod, "module github.com/QuentinRegnier/numan-backend/serverless/payment") {
		t.Fatalf("go.mod missing expected module path:\n%s", goMod)
	}
	if strings.Contains(goMod, "replace ") {
		t.Fatalf("standalone payment module must never use replace directives:\n%s", goMod)
	}
	if strings.Contains(goMod, "numan-backend/server/") || strings.Contains(goMod, "numan-backend/server ") || strings.Contains(goMod, "numan-backend/server\n") {
		t.Fatalf("standalone payment module must never reference numan-backend/server:\n%s", goMod)
	}

	forbiddenPrefixes := []string{
		"github.com/QuentinRegnier/numan-backend/server",
		"github.com/QuentinRegnier/numan-backend/internal",
		"database/sql",
		"github.com/lib/pq",
		"github.com/jackc/pgx",
		"go.mongodb.org/mongo-driver",
		"github.com/redis/go-redis",
		"github.com/golang-jwt/jwt",
		"github.com/gin-gonic/gin",
		"github.com/minio/minio-go",
	}

	fset := token.NewFileSet()
	err = filepath.WalkDir(modRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		parsed, errParse := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if errParse != nil {
			t.Fatalf("parse %s: %v", path, errParse)
		}
		for _, imp := range parsed.Imports {
			importPath := strings.Trim(imp.Path.Value, `"`)
			for _, forbidden := range forbiddenPrefixes {
				if importPath == forbidden || strings.HasPrefix(importPath, forbidden+"/") {
					t.Errorf("file %s imports forbidden package %q (matched %q)", path, importPath, forbidden)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module root: %v", err)
	}
}
