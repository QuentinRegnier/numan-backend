package schemas

import "reflect"

// BillingEntitlementsSchema defines the non-authoritative L2 MongoDB warm cache schema
// for collection "billing.entitlements". PostgreSQL billing.subscriptions remains authoritative.
var BillingEntitlementsSchema = map[string]reflect.Kind{
	"id":             reflect.Int64,
	"tier":           reflect.String,
	"status":         reflect.String,
	"valid_until_ms": reflect.Int64,
	"cache_version":  reflect.Int64,
	"updated_at_ms":  reflect.Int64,
}
