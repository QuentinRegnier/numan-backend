package numan_log

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
)

var snakeCaseEventKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// deprecatedLogKeys are fragmented raw keys replaced by canonical LogBuilder fluent methods
// (.ConversationID, .Worker, .Err / LogKeyErrorCode).
var deprecatedLogKeys = map[string]string{
	"conv_id": "use .ConversationID(id)",
	"worker":  "use .Worker(name)",
	"code":    "use .Err(appErr) or LogKeyErrorCode",
}

// Explicit, minimal allowlists for low-level encapsulation owners in server/internal/.
var (
	// Packages permitted to import stdlib "errors".
	allowErrorsImport = map[string]bool{
		// Exclusive owner of error primitives (New, Errorf, Is, As, Join, Unwrap).
		"internal/domain/numan_error": true,
		// Documented Go import-cycle exception: numan_error/response.go imports numan_log.
		"internal/domain/numan_log": true,
	}

	// Packages permitted to import github.com/rs/zerolog.
	allowZerologImport = map[string]bool{
		// Low-level zerolog bootstrap, sampling, and rotation.
		"internal/pkg/logger": true,
		// Sole DDD structured logging facade.
		"internal/domain/numan_log": true,
	}

	// Packages permitted to call fmt.Errorf.
	allowFmtErrorf = map[string]bool{
		// Exclusive owner of numan_error.Errorf.
		"internal/domain/numan_error": true,
	}

	// Packages permitted to call fmt.Print* / fmt.Fprint* (non-logging I/O formatting).
	allowFmtFprint = map[string]bool{
		// Emergency stderr fallback when diode buffer overflows or async writer fails to close.
		"internal/pkg/logger": true,
		// Prometheus text exposition format writer (/metrics).
		"internal/pkg/metrics": true,
		// In-memory test fakes (MinIO XML / Redis RESP responses).
		"internal/infrastructure/test": true,
	}
)

// TestLoggingAndErrorEncapsulationGuard enforces via Go AST inspection across all non-test
// Go files in server/internal/ (and Msg/Msgf rules in server/cmd/):
//  1. Zero direct imports of log, log/slog, github.com/rs/zerolog, or errors outside the allowlist.
//  2. Zero calls to fmt.Print*, fmt.Fprint*, or fmt.Errorf outside the allowlist (fmt.Sprintf allowed).
//  3. Zero calls to numan_log.*.Msgf(...).
//  4. Zero calls to numan_log.Fatal(...) anywhere under server/internal/ (cmd/ only).
//  5. Zero deprecated/fragmented raw keys ("conv_id", "worker", "code") in numan_log chains.
//  6. All literal .Msg(...) event keys in numan_log chains are strict ASCII English snake_case
//     (zero emojis, non-ASCII prose, spaces, or uppercase).
func TestLoggingAndErrorEncapsulationGuard(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)

	serverRoot := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", ".."))
	internalRoot := filepath.Join(serverRoot, "internal")
	cmdRoot := filepath.Join(serverRoot, "cmd")

	fset := token.NewFileSet()
	var violations []string

	inspectFile := func(fullPath string, isInternal bool) error {
		relPath, err := filepath.Rel(serverRoot, fullPath)
		if err != nil {
			return err
		}
		relPath = filepath.ToSlash(relPath)
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))

		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			return err
		}

		// 1. Check forbidden imports inside server/internal/.
		if isInternal {
			for _, imp := range file.Imports {
				impPath, unqErr := strconv.Unquote(imp.Path.Value)
				if unqErr != nil {
					continue
				}
				pos := fset.Position(imp.Pos())
				switch impPath {
				case "log", "log/slog":
					violations = append(violations, formatViolation(relPath, pos.Line, "forbidden stdlib logging import "+impPath))
				case "github.com/rs/zerolog":
					if !allowZerologImport[pkgDir] {
						violations = append(violations, formatViolation(relPath, pos.Line, "forbidden direct zerolog import (use internal/domain/numan_log)"))
					}
				case "errors":
					if !allowErrorsImport[pkgDir] {
						violations = append(violations, formatViolation(relPath, pos.Line, "forbidden direct errors import (use internal/domain/numan_error)"))
					}
				}
			}
		}

		// Collect local aliases for fmt and numan_log imports.
		fmtAliases := map[string]bool{}
		numanLogAliases := map[string]bool{}
		for _, imp := range file.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			alias := filepath.Base(impPath)
			if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
				alias = imp.Name.Name
			}
			if impPath == "fmt" {
				fmtAliases[alias] = true
			}
			if strings.HasSuffix(impPath, "/internal/domain/numan_log") {
				numanLogAliases[alias] = true
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pos := fset.Position(call.Pos())

			// 2. Check forbidden fmt.Print*, fmt.Fprint*, fmt.Errorf inside server/internal/.
			if isInternal {
				if ident, ok := sel.X.(*ast.Ident); ok && fmtAliases[ident.Name] {
					name := sel.Sel.Name
					if name == "Errorf" && !allowFmtErrorf[pkgDir] {
						violations = append(violations, formatViolation(relPath, pos.Line, "forbidden fmt.Errorf call (use numan_error.Errorf)"))
					}
					if (strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fprint")) && !allowFmtFprint[pkgDir] {
						violations = append(violations, formatViolation(relPath, pos.Line, "forbidden fmt."+name+" call (use numan_log)"))
					}
				}
			}

			// 3. Check numan_log.Fatal(...) outside cmd/.
			if isInternal {
				if ident, ok := sel.X.(*ast.Ident); ok && numanLogAliases[ident.Name] && sel.Sel.Name == "Fatal" {
					violations = append(violations, formatViolation(relPath, pos.Line, "forbidden numan_log.Fatal call outside cmd/"))
				}
			}

			// 4. Inspect numan_log fluent chains.
			if isNumanLogChain(sel.X, numanLogAliases) {
				method := sel.Sel.Name
				switch method {
				case "Msgf":
					violations = append(violations, formatViolation(relPath, pos.Line, "forbidden numan_log .Msgf(...) call (use structured fields + snake_case .Msg)"))
				case "Msg":
					if len(call.Args) == 1 {
						if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if msg, err := strconv.Unquote(lit.Value); err == nil {
								if hasNonASCII(msg) {
									violations = append(violations, formatViolation(relPath, pos.Line, "non-ASCII/emoji characters forbidden in .Msg("+lit.Value+")"))
								} else if !snakeCaseEventKeyRe.MatchString(msg) {
									violations = append(violations, formatViolation(relPath, pos.Line, "log message must be English snake_case event key, got "+lit.Value))
								}
							}
						}
					}
				case "Str", "Int", "Int64", "Float64", "Bool", "Uint32", "Bytes", "Interface", "Duration":
					if len(call.Args) >= 1 {
						if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if key, err := strconv.Unquote(lit.Value); err == nil {
								if hint, bad := deprecatedLogKeys[key]; bad {
									violations = append(violations, formatViolation(relPath, pos.Line, "deprecated fragmented log key "+lit.Value+" ("+hint+")"))
								}
							}
						}
					}
				}
			}
			return true
		})

		return nil
	}

	walkDir := func(root string, isInternal bool) {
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
			return inspectFile(path, isInternal)
		})
		require.NoError(t, err)
	}

	walkDir(internalRoot, true)
	walkDir(cmdRoot, false)

	if len(violations) > 0 {
		t.Fatalf("logging/error encapsulation guard found %d violation(s):\n%s", len(violations), strings.Join(violations, "\n"))
	}
}

func isNumanLogChain(expr ast.Expr, aliases map[string]bool) bool {
	if len(aliases) == 0 {
		return false
	}
	for expr != nil {
		switch e := expr.(type) {
		case *ast.CallExpr:
			expr = e.Fun
		case *ast.SelectorExpr:
			if ident, ok := e.X.(*ast.Ident); ok && aliases[ident.Name] {
				return true
			}
			expr = e.X
		default:
			return false
		}
	}
	return false
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}

func formatViolation(relPath string, line int, reason string) string {
	return relPath + ":" + strconv.Itoa(line) + ": " + reason
}
