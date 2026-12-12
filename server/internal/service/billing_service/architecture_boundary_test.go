package billing_service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serverRootDir(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "unable to determine caller path")
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", ".."))
}

// TestArchitecture_ServerNeverImportsPSPsOrPaymentService enforces strict DDD/Hexagonal isolation:
// server/ MUST NEVER import any PSP SDK (GoCardless, Mollie, Novalnet, Stripe, Adyen)
// or import the standalone serverless/payment module.
func TestArchitecture_ServerNeverImportsPSPsOrPaymentService(t *testing.T) {
	serverRoot := serverRootDir(t)
	forbiddenSubstrings := []string{
		"serverless/payment",
		"gocardless",
		"mollie",
		"novalnet",
		"github.com/stripe/stripe-go",
		"github.com/adyen/",
	}

	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(serverRoot, "internal"), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		parsed, errParse := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		require.NoError(t, errParse)
		for _, imp := range parsed.Imports {
			importPath := strings.ToLower(strings.Trim(imp.Path.Value, `"`))
			for _, bad := range forbiddenSubstrings {
				if strings.Contains(importPath, bad) {
					t.Errorf("DDD violation: %s imports forbidden payment/PSP dependency %q", path, importPath)
				}
			}
		}
		return nil
	})
	require.NoError(t, err)
}

// TestArchitecture_BillingDomainAndHandlerBoundaries verifies strict layered isolation:
//   - billing_models: pure domain structs/validators (zero infra, DB, repo, HTTP framework imports)
//   - billing_service: zero Gin, lib/pq, pgx, go-redis, mongo-driver, or direct infrastructure/postgres imports
//   - billing_handlers: thin HTTP adapter (zero direct DB/Redis/Mongo infrastructure or repository imports)
func TestArchitecture_BillingDomainAndHandlerBoundaries(t *testing.T) {
	serverRoot := serverRootDir(t)

	rules := []struct {
		dir       string
		forbidden []string
	}{
		{
			dir: filepath.Join(serverRoot, "internal", "domain", "models", "billing_models"),
			forbidden: []string{
				"database/sql",
				"github.com/gin-gonic/gin",
				"github.com/lib/pq",
				"github.com/redis/go-redis",
				"go.mongodb.org/mongo-driver",
				"github.com/minio/minio-go",
				"internal/repository/",
				"internal/infrastructure/",
				"internal/service/",
			},
		},
		{
			dir: filepath.Join(serverRoot, "internal", "service", "billing_service"),
			forbidden: []string{
				"github.com/gin-gonic/gin",
				"github.com/lib/pq",
				"github.com/jackc/pgx",
				"github.com/redis/go-redis",
				"go.mongodb.org/mongo-driver",
				"internal/infrastructure/postgres",
				"internal/infrastructure/redis",
				"internal/infrastructure/mongo",
				"internal/infrastructure/fx",
			},
		},
		{
			dir: filepath.Join(serverRoot, "internal", "api", "handlers", "billing_handlers"),
			forbidden: []string{
				"database/sql",
				"github.com/lib/pq",
				"github.com/redis/go-redis",
				"go.mongodb.org/mongo-driver",
				"github.com/minio/minio-go",
				"internal/infrastructure/postgres",
				"internal/infrastructure/redis",
				"internal/infrastructure/mongo",
				"internal/repository/postgres",
				"internal/repository/redis",
				"internal/repository/mongo",
			},
		},
	}

	fset := token.NewFileSet()
	for _, rule := range rules {
		err := filepath.WalkDir(rule.dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			parsed, errParse := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			require.NoError(t, errParse)
			for _, imp := range parsed.Imports {
				importPath := strings.Trim(imp.Path.Value, `"`)
				for _, bad := range rule.forbidden {
					if importPath == bad || strings.Contains(importPath, bad) {
						t.Errorf("layer boundary violation in %s: forbidden import %q (rule %q)", path, importPath, bad)
					}
				}
			}
			return nil
		})
		require.NoError(t, err)
	}
}

// TestArchitecture_ZeroFloatingPointInMonetaryCalculations ensures financial arithmetic files
// strictly use integer minor units / basis points / micros and never introduce float32 or float64.
func TestArchitecture_ZeroFloatingPointInMonetaryCalculations(t *testing.T) {
	serverRoot := serverRootDir(t)
	financialFiles := []string{
		filepath.Join(serverRoot, "internal", "service", "billing_service", "vat_engine.go"),
		filepath.Join(serverRoot, "internal", "service", "billing_service", "fx_provider.go"),
		filepath.Join(serverRoot, "internal", "service", "billing_service", "invoice_service.go"),
		filepath.Join(serverRoot, "internal", "service", "billing_service", "billing_service.go"),
		filepath.Join(serverRoot, "internal", "service", "billing_service", "price_catalog_service.go"),
		filepath.Join(serverRoot, "internal", "service", "billing_service", "export_service.go"),
		filepath.Join(serverRoot, "internal", "infrastructure", "fx", "frankfurter_provider.go"),
		filepath.Join(serverRoot, "internal", "domain", "models", "billing_models", "entitlement_policy.go"),
	}

	fset := token.NewFileSet()
	for _, file := range financialFiles {
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if ok && (ident.Name == "float64" || ident.Name == "float32") {
				pos := fset.Position(ident.Pos())
				t.Errorf("monetary invariant violation: %s:%d references floating-point type %s", pos.Filename, pos.Line, ident.Name)
			}
			return true
		})
	}
}

// TestArchitecture_BillingRoutesMatchSwaggerDocumentation verifies that every billing REST route
// registered in server/internal/api/routes.go is documented in server/docs/swagger.yaml.
func TestArchitecture_BillingRoutesMatchSwaggerDocumentation(t *testing.T) {
	serverRoot := serverRootDir(t)
	routesBytes, err := os.ReadFile(filepath.Join(serverRoot, "internal", "api", "routes.go"))
	require.NoError(t, err)
	swaggerBytes, err := os.ReadFile(filepath.Join(serverRoot, "docs", "swagger.yaml"))
	require.NoError(t, err)
	swaggerText := string(swaggerBytes)

	// Match secured.<METHOD>("/billing/...") and adminGroup.<METHOD>("/billing/...")
	re := regexp.MustCompile(`(secured|adminGroup)\.(GET|POST|PUT|DELETE|PATCH)\("(/billing/[^"]+)"`)
	matches := re.FindAllStringSubmatch(string(routesBytes), -1)
	require.NotEmpty(t, matches, "expected billing routes in routes.go")

	for _, m := range matches {
		group := m[1]
		method := strings.ToLower(m[2])
		routePath := m[3]
		expectedSwaggerPath := routePath
		if group == "adminGroup" {
			expectedSwaggerPath = "/admin" + routePath
		}
		pathHeader := "  " + expectedSwaggerPath + ":"
		assert.Contains(t, swaggerText, pathHeader, "billing route %s %s missing from swagger.yaml", strings.ToUpper(method), expectedSwaggerPath)

		idx := strings.Index(swaggerText, pathHeader)
		if idx >= 0 {
			end := idx + 400
			if end > len(swaggerText) {
				end = len(swaggerText)
			}
			snippet := swaggerText[idx:end]
			assert.Contains(t, snippet, "    "+method+":", "HTTP method %s missing under %s in swagger.yaml", method, expectedSwaggerPath)
		}
	}
}

// TestArchitecture_GracePeriodConfigOwnedByMainBackendOnly verifies that
// BILLING_SUBSCRIPTION_GRACE_PERIOD is managed exclusively by the main backend dynamic variable
// system (server/internal/variables/) and is NEVER configured in Kubernetes manifests/templates
// or mounted on serverless/payment.
func TestArchitecture_GracePeriodConfigOwnedByMainBackendOnly(t *testing.T) {
	serverRoot := serverRootDir(t)
	repoRoot := filepath.Clean(filepath.Join(serverRoot, ".."))

	// 1. MUST exist in server/internal/variables/billing_constants.go.
	billingVarsRaw, err := os.ReadFile(filepath.Join(serverRoot, "internal", "variables", "billing_constants.go"))
	require.NoError(t, err)
	assert.Contains(t, string(billingVarsRaw), "BillingSubscriptionGracePeriod", "BillingSubscriptionGracePeriod must be declared as a dynamic variable in server/internal/variables/")

	// 2. Must NOT exist in Kubernetes ConfigMaps, env templates, or app manifests.
	k8sForbiddenFiles := []string{
		filepath.Join(repoRoot, "k8s", "01-config", "configmaps.yaml"),
		filepath.Join(repoRoot, "k8s", "infrastructure.env.template"),
		filepath.Join(repoRoot, "k8s", "05-apps", "payment.yaml"),
		filepath.Join(repoRoot, "k8s", "05-apps", "api.yaml"),
	}
	for _, fpath := range k8sForbiddenFiles {
		raw, rErr := os.ReadFile(fpath)
		require.NoError(t, rErr)
		text := string(raw)
		assert.NotContains(t, text, "SUBSCRIPTION_GRACE_PERIOD", "%s must not contain SUBSCRIPTION_GRACE_PERIOD (now managed via Redis dynamic variables)", fpath)
		assert.NotContains(t, text, "BILLING_SUBSCRIPTION_GRACE_PERIOD", "%s must not contain BILLING_SUBSCRIPTION_GRACE_PERIOD (now managed via Redis dynamic variables)", fpath)
	}
}

// TestArchitecture_PriceAuditEventsStrictlyAppendOnlyAndTriggerProtected verifies both:
//  1. Application layer: zero Go code or routes in server/ perform UPDATE, DELETE, or TRUNCATE
//     against billing.price_audit_events.
//  2. Database schema layer: both server/schema.sql and docs/migrations/20261206_billing_platform.sql
//     define the BEFORE UPDATE OR DELETE immutability trigger trg_price_audit_events_immutable.
func TestArchitecture_PriceAuditEventsStrictlyAppendOnlyAndTriggerProtected(t *testing.T) {
	serverRoot := serverRootDir(t)
	repoRoot := filepath.Clean(filepath.Join(serverRoot, ".."))

	// 1. No Go source file in server/internal may issue UPDATE/DELETE/TRUNCATE on price_audit_events.
	forbiddenRe := regexp.MustCompile(`(?i)(UPDATE\s+billing\.price_audit_events|DELETE\s+FROM\s+billing\.price_audit_events|TRUNCATE\s+(TABLE\s+)?billing\.price_audit_events)`)
	err := filepath.WalkDir(filepath.Join(serverRoot, "internal"), func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return walkErr
		}
		raw, rErr := os.ReadFile(path)
		require.NoError(t, rErr)
		if forbiddenRe.Match(raw) {
			t.Errorf("audit immutability violation: %s contains forbidden mutation against billing.price_audit_events", path)
		}
		return nil
	})
	require.NoError(t, err)

	// 2. No route exposes audit mutation/deletion endpoints.
	routesRaw, err := os.ReadFile(filepath.Join(serverRoot, "internal", "api", "routes.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(routesRaw), "price_audit", "price_audit_events must not expose mutation endpoints")

	// 3. Both canonical schema.sql and migration define the DB-level BEFORE UPDATE OR DELETE trigger.
	for _, sqlPath := range []string{
		filepath.Join(serverRoot, "schema.sql"),
		filepath.Join(repoRoot, "docs", "migrations", "20261206_billing_platform.sql"),
	} {
		raw, rErr := os.ReadFile(sqlPath)
		require.NoError(t, rErr)
		text := string(raw)
		assert.Contains(t, text, "CREATE OR REPLACE FUNCTION billing.func_enforce_price_audit_immutability()", "missing audit immutability function in %s", sqlPath)
		assert.Contains(t, text, "CREATE TRIGGER trg_price_audit_events_immutable", "missing audit immutability trigger in %s", sqlPath)
		assert.Contains(t, text, "BEFORE UPDATE OR DELETE ON billing.price_audit_events", "trigger must block UPDATE and DELETE in %s", sqlPath)
		assert.Contains(t, text, "CREATE TABLE IF NOT EXISTS billing.price_cache_outbox", "missing transactional price_cache_outbox table in %s", sqlPath)
	}
}
