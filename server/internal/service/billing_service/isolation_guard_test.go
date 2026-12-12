package billing_service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestServerPSPIsolationGuard enforces via Go AST inspection across all non-test Go files
// in server/internal/ and server/cmd/:
//  1. ZERO imports of any PSP SDK (gocardless, mollie, novalnet, stripe, adyen) or serverless/payment.
//  2. ZERO references to PSP secret environment variables (GOCARDLESS_API_TOKEN, MOLLIE_API_KEY,
//     NOVALNET_API_KEY, WEBHOOK_SECRET_ACTIVE, BILLING_IBAN_HASH_PEPPER) in string literals or identifiers.
func TestServerPSPIsolationGuard(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)

	serverRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", ".."))
	internalRoot := filepath.Join(serverRoot, "internal")
	cmdRoot := filepath.Join(serverRoot, "cmd")

	forbiddenImportSubstrings := []string{
		"gocardless",
		"mollie",
		"novalnet",
		"stripe",
		"adyen",
		"serverless/payment",
	}

	forbiddenSecretRefs := []string{
		"GOCARDLESS_API_TOKEN",
		"MOLLIE_API_KEY",
		"NOVALNET_API_KEY",
		"WEBHOOK_SECRET_ACTIVE",
		"BILLING_IBAN_HASH_PEPPER",
	}

	fset := token.NewFileSet()
	var violations []string

	inspectFile := func(fullPath string) error {
		relPath, err := filepath.Rel(serverRoot, fullPath)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)

		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			return err
		}

		// 1. Check all import specs against forbidden PSP SDKs and serverless/payment module.
		for _, imp := range file.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			lowerPath := strings.ToLower(impPath)
			pos := fset.Position(imp.Pos())
			for _, forbidden := range forbiddenImportSubstrings {
				if strings.Contains(lowerPath, forbidden) {
					violations = append(violations, relPath+":"+strconv.Itoa(pos.Line)+": forbidden PSP/payment-module import "+impPath)
				}
			}
		}

		// 2. Check all string literals and identifiers for forbidden PSP secret env vars.
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BasicLit:
				if node.Kind == token.STRING {
					if val, unqErr := strconv.Unquote(node.Value); unqErr == nil {
						pos := fset.Position(node.Pos())
						for _, secretName := range forbiddenSecretRefs {
							if strings.Contains(val, secretName) {
								violations = append(violations, relPath+":"+strconv.Itoa(pos.Line)+": forbidden PSP secret env var reference "+secretName)
							}
						}
					}
				}
			case *ast.Ident:
				pos := fset.Position(node.Pos())
				for _, secretName := range forbiddenSecretRefs {
					if strings.Contains(node.Name, secretName) {
						violations = append(violations, relPath+":"+strconv.Itoa(pos.Line)+": forbidden PSP secret identifier "+node.Name)
					}
				}
			}
			return true
		})

		return nil
	}

	walkRoot := func(root string) {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "docs" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			return inspectFile(path)
		})
		require.NoError(t, err)
	}

	walkRoot(internalRoot)
	walkRoot(cmdRoot)

	if len(violations) > 0 {
		t.Fatalf("server PSP isolation guard found %d violation(s):\n%s", len(violations), strings.Join(violations, "\n"))
	}
}

// TestMonetaryEnginesZeroFloatGuard verifies via Go AST that vat_engine.go and pdf_generator.go
// contain ZERO float32 or float64 type/conversion references (strict integer monetary arithmetic).
func TestMonetaryEnginesZeroFloatGuard(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	pkgDir := filepath.Dir(currentFile)

	fset := token.NewFileSet()
	for _, filename := range []string{"vat_engine.go", "pdf_generator.go", "plans.go"} {
		fullPath := filepath.Join(pkgDir, filename)
		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		require.NoError(t, err)

		ast.Inspect(file, func(n ast.Node) bool {
			if ident, isIdent := n.(*ast.Ident); isIdent {
				if ident.Name == "float32" || ident.Name == "float64" {
					pos := fset.Position(ident.Pos())
					t.Errorf("%s:%d: forbidden floating-point type %s in monetary engine", filename, pos.Line, ident.Name)
				}
			}
			return true
		})
	}
}
