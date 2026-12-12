package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func validBaseEnv() map[string]string {
	return map[string]string{
		"PORT":                              "8080",
		"METRICS_PORT":                      "9090",
		"LOG_LEVEL":                         "info",
		"PAYMENT_ACTIVE_PROVIDER":           "mock",
		"PAYMENT_PROVIDERS_ENABLED":         "mock",
		"MOCK_WEBHOOK_SECRET_ACTIVE":        "mock-webhook-secret-active-0001",
		"MOCK_WEBHOOK_SECRET_PREVIOUS":      "mock-webhook-secret-prev-000001",
		"PAYMENT_INGEST_URL":                "http://numan-api:8080",
		"PAYMENT_CMD_HMAC_KEYS":             "cmd-k1:cmd-secret-direction1-00000001",
		"PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID": "ing-k1",
		"PAYMENT_INGEST_HMAC_KEYS":          "ing-k1:ingest-secret-direction2-00001",
		"BILLING_IBAN_HASH_PEPPER":          "iban-hash-pepper-secret-0000001",
		"BILLING_IBAN_HASH_VERSION":         "v1",
	}
}

func lookupMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadValidConfigAndSafeSummary(t *testing.T) {
	env := validBaseEnv()
	cfg, err := LoadFromLookup(lookupMap(env))
	if err != nil {
		t.Fatalf("LoadFromLookup failed: %v", err)
	}
	if cfg.ActiveProvider != "mock" {
		t.Fatalf("expected active provider mock, got %q", cfg.ActiveProvider)
	}

	summaryBytes, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	summaryStr := string(summaryBytes)
	secretValues := []string{
		env["MOCK_WEBHOOK_SECRET_ACTIVE"],
		env["MOCK_WEBHOOK_SECRET_PREVIOUS"],
		"cmd-secret-direction1-00000001",
		"ingest-secret-direction2-00001",
		env["BILLING_IBAN_HASH_PEPPER"],
	}
	for _, secret := range secretValues {
		if strings.Contains(summaryStr, secret) {
			t.Fatalf("SafeSummary leaked secret %q: %s", secret, summaryStr)
		}
		if strings.Contains(cfg.String(), secret) {
			t.Fatalf("Config.String() leaked secret %q", secret)
		}
	}
}

func TestConfigValidationFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(m map[string]string)
	}{
		{
			name:   "same port and metrics port",
			mutate: func(m map[string]string) { m["METRICS_PORT"] = "8080" },
		},
		{
			name:   "active provider not in enabled list",
			mutate: func(m map[string]string) { m["PAYMENT_ACTIVE_PROVIDER"] = "mollie" },
		},
		{
			name: "unsupported provider",
			mutate: func(m map[string]string) {
				m["PAYMENT_ACTIVE_PROVIDER"] = "stripe"
				m["PAYMENT_PROVIDERS_ENABLED"] = "stripe"
			},
		},
		{
			name: "direction 1 and direction 2 share secret",
			mutate: func(m map[string]string) {
				m["PAYMENT_INGEST_HMAC_KEYS"] = "ing-k1:cmd-secret-direction1-00000001"
			},
		},
		{
			name: "direction 1 reuses webhook secret",
			mutate: func(m map[string]string) {
				m["PAYMENT_CMD_HMAC_KEYS"] = "cmd-k1:" + m["MOCK_WEBHOOK_SECRET_ACTIVE"]
			},
		},
		{
			name: "direction 2 reuses webhook secret",
			mutate: func(m map[string]string) {
				m["PAYMENT_INGEST_HMAC_KEYS"] = "ing-k1:" + m["MOCK_WEBHOOK_SECRET_PREVIOUS"]
			},
		},
		{
			name: "direction 1 reuses IBAN pepper",
			mutate: func(m map[string]string) {
				m["PAYMENT_CMD_HMAC_KEYS"] = "cmd-k1:" + m["BILLING_IBAN_HASH_PEPPER"]
			},
		},
		{
			name:   "active ingest kid missing from ring",
			mutate: func(m map[string]string) { m["PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID"] = "missing" },
		},
		{
			name:   "short IBAN pepper",
			mutate: func(m map[string]string) { m["BILLING_IBAN_HASH_PEPPER"] = "short" },
		},
		{
			name:   "clock skew above 300s",
			mutate: func(m map[string]string) { m["PAYMENT_CLOCK_SKEW_SECONDS"] = "301" },
		},
		{
			name:   "require TLS with http ingest URL",
			mutate: func(m map[string]string) { m["INTERNAL_REQUIRE_TLS"] = "true" },
		},
		{
			name: "require TLS rejects plain http PSP base URL",
			mutate: func(m map[string]string) {
				m["INTERNAL_REQUIRE_TLS"] = "true"
				m["PAYMENT_INGEST_URL"] = "https://numan-api:8080"
				m["PAYMENT_PROVIDERS_ENABLED"] = "mock,gocardless"
				m["GOCARDLESS_API_TOKEN"] = "gc-token"
				m["GOCARDLESS_BASE_URL"] = "http://insecure.gocardless.example"
				m["GOCARDLESS_WEBHOOK_SECRET_ACTIVE"] = "gc-webhook-secret-active-000001"
			},
		},
		{
			name: "gocardless missing token",
			mutate: func(m map[string]string) {
				m["PAYMENT_PROVIDERS_ENABLED"] = "mock,gocardless"
				m["GOCARDLESS_WEBHOOK_SECRET_ACTIVE"] = "gc-webhook-secret-active-000001"
			},
		},
		{
			name: "novalnet missing tariff",
			mutate: func(m map[string]string) {
				m["PAYMENT_PROVIDERS_ENABLED"] = "mock,novalnet"
				m["NOVALNET_API_KEY"] = "nn-api-key"
				m["NOVALNET_WEBHOOK_SECRET_ACTIVE"] = "nn-webhook-secret-active-000001"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validBaseEnv()
			tc.mutate(env)
			if _, err := LoadFromLookup(lookupMap(env)); err == nil {
				t.Fatalf("expected validation error for case %q, got nil", tc.name)
			}
		})
	}
}

func TestAllFourProvidersEnabledValid(t *testing.T) {
	env := validBaseEnv()
	env["PAYMENT_PROVIDERS_ENABLED"] = "mock,gocardless,mollie,novalnet"
	env["GOCARDLESS_API_TOKEN"] = "sandbox_gc_token"
	env["GOCARDLESS_WEBHOOK_SECRET_ACTIVE"] = "gc-webhook-secret-active-000001"
	env["MOLLIE_API_KEY"] = "test_mollie_key"
	env["MOLLIE_WEBHOOK_SECRET_ACTIVE"] = "mollie-webhook-secret-active-01"
	env["NOVALNET_API_KEY"] = "nn-api-key"
	env["NOVALNET_TARIFF_ID"] = "10004"
	env["NOVALNET_WEBHOOK_SECRET_ACTIVE"] = "nn-webhook-secret-active-000001"

	cfg, err := LoadFromLookup(lookupMap(env))
	if err != nil {
		t.Fatalf("expected all-4-providers config to be valid, got: %v", err)
	}
	for _, p := range []string{"mock", "gocardless", "mollie", "novalnet"} {
		if !cfg.IsProviderEnabled(p) {
			t.Fatalf("expected provider %q to be enabled", p)
		}
	}
}
