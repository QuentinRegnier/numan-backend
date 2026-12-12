// Package config loads and fail-fast validates all runtime configuration for
// the standalone numan-payment service. It deliberately contains ZERO database,
// Redis, MongoDB, JWT, or MinIO credentials.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

const (
	DefaultPort                = "8080"
	DefaultMetricsPort         = "9090"
	DefaultLogLevel            = "info"
	DefaultGoCardlessBaseURL   = "https://api-sandbox.gocardless.com"
	DefaultMollieBaseURL       = "https://api.mollie.com/v2"
	DefaultNovalnetBaseURL     = "https://payport.novalnet.de/v2"
	DefaultHTTPTimeoutMs       = int64(10000)
	DefaultMaxCmdBodyBytes     = int64(262144)  // 256 KiB
	DefaultMaxWebhookBodyBytes = int64(1048576) // 1 MiB
	DefaultClockSkewSeconds    = int64(60)
	MaxClockSkewSeconds        = int64(300)
	DefaultHealthTimeoutMs     = int64(3000)
	DefaultShutdownDrainMs     = int64(0)
	MaxShutdownDrainMs         = int64(15000)
	MinSecretLength            = 16
)

// GoCardlessConfig holds credentials and dual webhook secrets for GoCardless.
type GoCardlessConfig struct {
	APIToken              string
	BaseURL               string
	WebhookSecretActive   string
	WebhookSecretPrevious string
}

// MollieConfig holds credentials and optional dual webhook secrets for Mollie.
type MollieConfig struct {
	APIKey                string
	BaseURL               string
	WebhookSecretActive   string
	WebhookSecretPrevious string
}

// NovalnetConfig holds credentials and dual webhook secrets for Novalnet.
type NovalnetConfig struct {
	APIKey                string
	TariffID              string
	ProductActivationKey  string
	BaseURL               string
	WebhookSecretActive   string
	WebhookSecretPrevious string
}

// MockConfig holds dual webhook secrets for the deterministic mock provider.
type MockConfig struct {
	WebhookSecretActive   string
	WebhookSecretPrevious string
}

// Config encapsulates all validated runtime settings for numan-payment.
type Config struct {
	AppEnv      string
	Port        string
	MetricsPort string
	LogLevel    string

	ActiveProvider   string
	EnabledProviders []string

	GoCardless GoCardlessConfig
	Mollie     MollieConfig
	Novalnet   NovalnetConfig
	Mock       MockConfig

	PaymentIngestURL   string
	InternalRequireTLS bool
	InternalTLSCAFile  string

	// Direction 1 (server -> payment) verification key ring.
	CmdHMACKeys map[string]string

	// Direction 2 (payment -> server) signing key ring and active key ID.
	IngestHMACActiveKeyID string
	IngestHMACKeys        map[string]string

	// IBAN privacy hashing parameters.
	IBANHashPepper  string
	IBANHashVersion string

	// Timeouts and body size bounds.
	HTTPTimeout         time.Duration
	MaxCmdBodyBytes     int64
	MaxWebhookBodyBytes int64
	ClockSkew           time.Duration
	HealthTimeout       time.Duration
	ShutdownDrain       time.Duration
}

// LoadFromEnv reads and validates configuration from process environment variables.
func LoadFromEnv() (*Config, error) {
	return LoadFromLookup(os.Getenv)
}

// LoadFromLookup reads and validates configuration from an injected lookup function.
func LoadFromLookup(getenv func(string) string) (*Config, error) {
	httpTimeoutMs, err := getInt64DefaultStrict(getenv, "PAYMENT_HTTP_TIMEOUT_MS", DefaultHTTPTimeoutMs)
	if err != nil {
		return nil, err
	}
	maxCmdBody, err := getInt64DefaultStrict(getenv, "PAYMENT_MAX_CMD_BODY_BYTES", DefaultMaxCmdBodyBytes)
	if err != nil {
		return nil, err
	}
	maxWebhookBody, err := getInt64DefaultStrict(getenv, "PAYMENT_MAX_WEBHOOK_BODY_BYTES", DefaultMaxWebhookBodyBytes)
	if err != nil {
		return nil, err
	}
	clockSkewSec, err := getInt64DefaultStrict(getenv, "PAYMENT_CLOCK_SKEW_SECONDS", DefaultClockSkewSeconds)
	if err != nil {
		return nil, err
	}
	healthTimeoutMs, err := getInt64DefaultStrict(getenv, "PAYMENT_HEALTH_TIMEOUT_MS", DefaultHealthTimeoutMs)
	if err != nil {
		return nil, err
	}
	shutdownDrainMs, err := getInt64DefaultStrict(getenv, "PAYMENT_SHUTDOWN_DRAIN_MS", DefaultShutdownDrainMs)
	if err != nil {
		return nil, err
	}

	cmdKeys, err := parseKeyRingStrict("PAYMENT_CMD_HMAC_KEYS", getenv("PAYMENT_CMD_HMAC_KEYS"))
	if err != nil {
		return nil, err
	}
	ingestKeys, err := parseKeyRingStrict("PAYMENT_INGEST_HMAC_KEYS", getenv("PAYMENT_INGEST_HMAC_KEYS"))
	if err != nil {
		return nil, err
	}

	activeProvider := strings.ToLower(strings.TrimSpace(getenv("PAYMENT_ACTIVE_PROVIDER")))
	enabledProviders := parseCSVLower(getenv("PAYMENT_PROVIDERS_ENABLED"))

	cfg := &Config{
		AppEnv:           strings.ToLower(strings.TrimSpace(getenv("APP_ENV"))),
		Port:             getStringDefault(getenv, "PORT", DefaultPort),
		MetricsPort:      getStringDefault(getenv, "METRICS_PORT", DefaultMetricsPort),
		LogLevel:         strings.ToLower(getStringDefault(getenv, "LOG_LEVEL", DefaultLogLevel)),
		ActiveProvider:   activeProvider,
		EnabledProviders: enabledProviders,
		GoCardless: GoCardlessConfig{
			APIToken:              strings.TrimSpace(getenv("GOCARDLESS_API_TOKEN")),
			BaseURL:               strings.TrimRight(getStringDefault(getenv, "GOCARDLESS_BASE_URL", DefaultGoCardlessBaseURL), "/"),
			WebhookSecretActive:   strings.TrimSpace(getenv("GOCARDLESS_WEBHOOK_SECRET_ACTIVE")),
			WebhookSecretPrevious: strings.TrimSpace(getenv("GOCARDLESS_WEBHOOK_SECRET_PREVIOUS")),
		},
		Mollie: MollieConfig{
			APIKey:                strings.TrimSpace(getenv("MOLLIE_API_KEY")),
			BaseURL:               strings.TrimRight(getStringDefault(getenv, "MOLLIE_BASE_URL", DefaultMollieBaseURL), "/"),
			WebhookSecretActive:   strings.TrimSpace(getenv("MOLLIE_WEBHOOK_SECRET_ACTIVE")),
			WebhookSecretPrevious: strings.TrimSpace(getenv("MOLLIE_WEBHOOK_SECRET_PREVIOUS")),
		},
		Novalnet: NovalnetConfig{
			APIKey:                strings.TrimSpace(getenv("NOVALNET_API_KEY")),
			TariffID:              strings.TrimSpace(getenv("NOVALNET_TARIFF_ID")),
			ProductActivationKey:  strings.TrimSpace(getenv("NOVALNET_PRODUCT_ACTIVATION_KEY")),
			BaseURL:               strings.TrimRight(getStringDefault(getenv, "NOVALNET_BASE_URL", DefaultNovalnetBaseURL), "/"),
			WebhookSecretActive:   strings.TrimSpace(getenv("NOVALNET_WEBHOOK_SECRET_ACTIVE")),
			WebhookSecretPrevious: strings.TrimSpace(getenv("NOVALNET_WEBHOOK_SECRET_PREVIOUS")),
		},
		Mock: MockConfig{
			WebhookSecretActive:   strings.TrimSpace(getenv("MOCK_WEBHOOK_SECRET_ACTIVE")),
			WebhookSecretPrevious: strings.TrimSpace(getenv("MOCK_WEBHOOK_SECRET_PREVIOUS")),
		},
		PaymentIngestURL:      strings.TrimRight(strings.TrimSpace(getenv("PAYMENT_INGEST_URL")), "/"),
		InternalRequireTLS:    strings.EqualFold(strings.TrimSpace(getenv("INTERNAL_REQUIRE_TLS")), "true"),
		InternalTLSCAFile:     strings.TrimSpace(getenv("INTERNAL_TLS_CA_FILE")),
		CmdHMACKeys:           cmdKeys,
		IngestHMACActiveKeyID: strings.TrimSpace(getenv("PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID")),
		IngestHMACKeys:        ingestKeys,
		IBANHashPepper:        strings.TrimSpace(getenv("BILLING_IBAN_HASH_PEPPER")),
		IBANHashVersion:       getStringDefault(getenv, "BILLING_IBAN_HASH_VERSION", iban.DefaultHashVersion),
		HTTPTimeout:           time.Duration(httpTimeoutMs) * time.Millisecond,
		MaxCmdBodyBytes:       maxCmdBody,
		MaxWebhookBodyBytes:   maxWebhookBody,
		ClockSkew:             time.Duration(clockSkewSec) * time.Second,
		HealthTimeout:         time.Duration(healthTimeoutMs) * time.Millisecond,
		ShutdownDrain:         time.Duration(shutdownDrainMs) * time.Millisecond,
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate enforces strict fail-fast invariants on every setting and secret separation rule.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if err := validatePort("PORT", c.Port); err != nil {
		return err
	}
	if err := validatePort("METRICS_PORT", c.MetricsPort); err != nil {
		return err
	}
	if c.Port == c.MetricsPort {
		return errors.New("PORT and METRICS_PORT must be distinct")
	}

	if !contract.IsSupportedProvider(c.ActiveProvider) {
		return fmt.Errorf("PAYMENT_ACTIVE_PROVIDER %q must be one of mock, gocardless, mollie, novalnet", c.ActiveProvider)
	}
	if len(c.EnabledProviders) == 0 {
		return errors.New("PAYMENT_PROVIDERS_ENABLED is required and must contain PAYMENT_ACTIVE_PROVIDER")
	}

	enabledSet := make(map[string]bool, len(c.EnabledProviders))
	for _, p := range c.EnabledProviders {
		if !contract.IsSupportedProvider(p) {
			return fmt.Errorf("PAYMENT_PROVIDERS_ENABLED contains unsupported provider %q", p)
		}
		enabledSet[p] = true
	}
	if !enabledSet[c.ActiveProvider] {
		return fmt.Errorf("PAYMENT_PROVIDERS_ENABLED must contain PAYMENT_ACTIVE_PROVIDER (%q)", c.ActiveProvider)
	}

	isProd := strings.EqualFold(c.AppEnv, "production") || strings.EqualFold(c.AppEnv, "prod")
	requirePSPTLS := c.InternalRequireTLS || isProd

	// Validate enabled provider credentials & base URLs.
	if enabledSet[contract.ProviderGoCardless] {
		if c.GoCardless.APIToken == "" {
			return errors.New("GOCARDLESS_API_TOKEN is required when gocardless is enabled")
		}
		if err := validateHTTPURL("GOCARDLESS_BASE_URL", c.GoCardless.BaseURL, requirePSPTLS); err != nil {
			return err
		}
		if len(c.GoCardless.WebhookSecretActive) < MinSecretLength {
			return errors.New("GOCARDLESS_WEBHOOK_SECRET_ACTIVE must be at least 16 characters when gocardless is enabled")
		}
		if c.GoCardless.WebhookSecretPrevious != "" && len(c.GoCardless.WebhookSecretPrevious) < MinSecretLength {
			return errors.New("GOCARDLESS_WEBHOOK_SECRET_PREVIOUS must be at least 16 characters when set")
		}
	}
	if enabledSet[contract.ProviderMollie] {
		if c.Mollie.APIKey == "" {
			return errors.New("MOLLIE_API_KEY is required when mollie is enabled")
		}
		if err := validateHTTPURL("MOLLIE_BASE_URL", c.Mollie.BaseURL, requirePSPTLS); err != nil {
			return err
		}
		if c.Mollie.WebhookSecretActive != "" && len(c.Mollie.WebhookSecretActive) < MinSecretLength {
			return errors.New("MOLLIE_WEBHOOK_SECRET_ACTIVE must be at least 16 characters when set")
		}
		if c.Mollie.WebhookSecretPrevious != "" && len(c.Mollie.WebhookSecretPrevious) < MinSecretLength {
			return errors.New("MOLLIE_WEBHOOK_SECRET_PREVIOUS must be at least 16 characters when set")
		}
	}
	if enabledSet[contract.ProviderNovalnet] {
		if c.Novalnet.APIKey == "" {
			return errors.New("NOVALNET_API_KEY is required when novalnet is enabled")
		}
		if c.Novalnet.TariffID == "" {
			return errors.New("NOVALNET_TARIFF_ID is required when novalnet is enabled")
		}
		if err := validateHTTPURL("NOVALNET_BASE_URL", c.Novalnet.BaseURL, requirePSPTLS); err != nil {
			return err
		}
		if len(c.Novalnet.WebhookSecretActive) < MinSecretLength {
			return errors.New("NOVALNET_WEBHOOK_SECRET_ACTIVE must be at least 16 characters when novalnet is enabled")
		}
		if c.Novalnet.WebhookSecretPrevious != "" && len(c.Novalnet.WebhookSecretPrevious) < MinSecretLength {
			return errors.New("NOVALNET_WEBHOOK_SECRET_PREVIOUS must be at least 16 characters when set")
		}
	}
	if enabledSet[contract.ProviderMock] {
		if isProd {
			return errors.New("mock payment provider must not be enabled when APP_ENV=production")
		}
		if len(c.Mock.WebhookSecretActive) < MinSecretLength {
			return errors.New("MOCK_WEBHOOK_SECRET_ACTIVE must be at least 16 characters when mock is enabled")
		}
		if c.Mock.WebhookSecretPrevious != "" && len(c.Mock.WebhookSecretPrevious) < MinSecretLength {
			return errors.New("MOCK_WEBHOOK_SECRET_PREVIOUS must be at least 16 characters when set")
		}
	}

	// Internal ingest endpoint validation.
	if err := validateHTTPURL("PAYMENT_INGEST_URL", c.PaymentIngestURL, c.InternalRequireTLS); err != nil {
		return err
	}
	if c.InternalTLSCAFile != "" {
		info, err := os.Stat(c.InternalTLSCAFile)
		if err != nil || info.IsDir() {
			return fmt.Errorf("INTERNAL_TLS_CA_FILE %q must reference a readable CA file", c.InternalTLSCAFile)
		}
	}

	// Direction 1 & Direction 2 HMAC key rings.
	if len(c.CmdHMACKeys) == 0 {
		return errors.New("PAYMENT_CMD_HMAC_KEYS is required (format: kid:secret,...)")
	}
	for kid, sec := range c.CmdHMACKeys {
		if len(sec) < auth.MinSecretBytes {
			return fmt.Errorf("PAYMENT_CMD_HMAC_KEYS entry %q must be at least %d characters", kid, auth.MinSecretBytes)
		}
	}

	if len(c.IngestHMACKeys) == 0 {
		return errors.New("PAYMENT_INGEST_HMAC_KEYS is required (format: kid:secret,...)")
	}
	for kid, sec := range c.IngestHMACKeys {
		if len(sec) < auth.MinSecretBytes {
			return fmt.Errorf("PAYMENT_INGEST_HMAC_KEYS entry %q must be at least %d characters", kid, auth.MinSecretBytes)
		}
	}
	if c.IngestHMACActiveKeyID == "" {
		return errors.New("PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID is required")
	}
	if _, ok := c.IngestHMACKeys[c.IngestHMACActiveKeyID]; !ok {
		return fmt.Errorf("PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID %q not found in PAYMENT_INGEST_HMAC_KEYS", c.IngestHMACActiveKeyID)
	}

	// IBAN privacy pepper & version.
	if _, err := iban.NewHasher(c.IBANHashPepper, c.IBANHashVersion); err != nil {
		return fmt.Errorf("IBAN privacy configuration invalid: %w", err)
	}

	// Enforce cryptographic domain separation:
	// 1) Direction 1 and Direction 2 HMAC secrets must be disjoint.
	// 2) Neither Direction 1 nor Direction 2 keys may reuse ANY PSP webhook secret or IBAN pepper.
	if err := c.validateSecretSeparation(); err != nil {
		return err
	}

	// Timeouts & size bounds.
	if c.HTTPTimeout < 100*time.Millisecond || c.HTTPTimeout > 120*time.Second {
		return errors.New("PAYMENT_HTTP_TIMEOUT_MS must be between 100 and 120000")
	}
	if c.MaxCmdBodyBytes < 1024 || c.MaxCmdBodyBytes > 10<<20 {
		return errors.New("PAYMENT_MAX_CMD_BODY_BYTES must be between 1024 and 10MiB")
	}
	if c.MaxWebhookBodyBytes < 1024 || c.MaxWebhookBodyBytes > 10<<20 {
		return errors.New("PAYMENT_MAX_WEBHOOK_BODY_BYTES must be between 1024 and 10MiB")
	}
	if c.ClockSkew < 0 || c.ClockSkew > time.Duration(MaxClockSkewSeconds)*time.Second {
		return fmt.Errorf("PAYMENT_CLOCK_SKEW_SECONDS must be between 0 and %d", MaxClockSkewSeconds)
	}
	if c.HealthTimeout < 100*time.Millisecond || c.HealthTimeout > 30*time.Second {
		return errors.New("PAYMENT_HEALTH_TIMEOUT_MS must be between 100 and 30000")
	}
	if c.ShutdownDrain < 0 || c.ShutdownDrain > time.Duration(MaxShutdownDrainMs)*time.Millisecond {
		return fmt.Errorf("PAYMENT_SHUTDOWN_DRAIN_MS must be between 0 and %d", MaxShutdownDrainMs)
	}

	return nil
}

func (c *Config) validateSecretSeparation() error {
	webhookSecrets := map[string]string{
		"GOCARDLESS_WEBHOOK_SECRET_ACTIVE":   c.GoCardless.WebhookSecretActive,
		"GOCARDLESS_WEBHOOK_SECRET_PREVIOUS": c.GoCardless.WebhookSecretPrevious,
		"MOLLIE_WEBHOOK_SECRET_ACTIVE":       c.Mollie.WebhookSecretActive,
		"MOLLIE_WEBHOOK_SECRET_PREVIOUS":     c.Mollie.WebhookSecretPrevious,
		"NOVALNET_WEBHOOK_SECRET_ACTIVE":     c.Novalnet.WebhookSecretActive,
		"NOVALNET_WEBHOOK_SECRET_PREVIOUS":   c.Novalnet.WebhookSecretPrevious,
		"MOCK_WEBHOOK_SECRET_ACTIVE":         c.Mock.WebhookSecretActive,
		"MOCK_WEBHOOK_SECRET_PREVIOUS":       c.Mock.WebhookSecretPrevious,
	}

	cmdSet := make(map[string]string, len(c.CmdHMACKeys))
	for kid, sec := range c.CmdHMACKeys {
		cmdSet[sec] = kid
		if sec == c.IBANHashPepper {
			return fmt.Errorf("PAYMENT_CMD_HMAC_KEYS[%q] must not reuse BILLING_IBAN_HASH_PEPPER", kid)
		}
		for whName, whSec := range webhookSecrets {
			if whSec != "" && sec == whSec {
				return fmt.Errorf("PAYMENT_CMD_HMAC_KEYS[%q] must not reuse %s", kid, whName)
			}
		}
	}

	for kid, sec := range c.IngestHMACKeys {
		if otherKid, dup := cmdSet[sec]; dup {
			return fmt.Errorf("PAYMENT_INGEST_HMAC_KEYS[%q] must not share a secret with PAYMENT_CMD_HMAC_KEYS[%q]", kid, otherKid)
		}
		if sec == c.IBANHashPepper {
			return fmt.Errorf("PAYMENT_INGEST_HMAC_KEYS[%q] must not reuse BILLING_IBAN_HASH_PEPPER", kid)
		}
		for whName, whSec := range webhookSecrets {
			if whSec != "" && sec == whSec {
				return fmt.Errorf("PAYMENT_INGEST_HMAC_KEYS[%q] must not reuse %s", kid, whName)
			}
		}
	}
	return nil
}

// IsProviderEnabled returns true if provider is listed in EnabledProviders.
func (c *Config) IsProviderEnabled(provider string) bool {
	target := strings.ToLower(strings.TrimSpace(provider))
	for _, p := range c.EnabledProviders {
		if p == target {
			return true
		}
	}
	return false
}

// ActiveIngestSecret returns the secret for IngestHMACActiveKeyID.
func (c *Config) ActiveIngestSecret() string {
	return c.IngestHMACKeys[c.IngestHMACActiveKeyID]
}

// SafeSummary returns a structured, secret-free summary safe for startup logs.
func (c *Config) SafeSummary() map[string]any {
	cmdKeyIDs := sortedMapKeys(c.CmdHMACKeys)
	ingestKeyIDs := sortedMapKeys(c.IngestHMACKeys)
	enabled := append([]string(nil), c.EnabledProviders...)
	sort.Strings(enabled)

	return map[string]any{
		"port":                       c.Port,
		"metrics_port":               c.MetricsPort,
		"log_level":                  c.LogLevel,
		"active_provider":            c.ActiveProvider,
		"enabled_providers":          enabled,
		"payment_ingest_url":         redactURLCredentials(c.PaymentIngestURL),
		"internal_require_tls":       c.InternalRequireTLS,
		"internal_tls_ca_configured": c.InternalTLSCAFile != "",
		"cmd_hmac_key_ids":           cmdKeyIDs,
		"ingest_hmac_active_key_id":  c.IngestHMACActiveKeyID,
		"ingest_hmac_key_ids":        ingestKeyIDs,
		"iban_hash_version":          c.IBANHashVersion,
		"http_timeout_ms":            c.HTTPTimeout.Milliseconds(),
		"max_cmd_body_bytes":         c.MaxCmdBodyBytes,
		"max_webhook_body_bytes":     c.MaxWebhookBodyBytes,
		"clock_skew_seconds":         int64(c.ClockSkew.Seconds()),
		"health_timeout_ms":          c.HealthTimeout.Milliseconds(),
	}
}

// String returns a redacted representation so fmt printing can never dump secrets.
func (c *Config) String() string {
	if c == nil {
		return "<nil Config>"
	}
	return fmt.Sprintf("Config{port=%s metrics_port=%s active_provider=%s enabled=%v ingest_url=%s}",
		c.Port, c.MetricsPort, c.ActiveProvider, c.EnabledProviders, redactURLCredentials(c.PaymentIngestURL))
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func validatePort(name, raw string) error {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s %q must be a valid TCP port (1..65535)", name, raw)
	}
	return nil
}

func redactURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	return u.Redacted()
}

func validateHTTPURL(name, raw string, requireTLS bool) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s %q must be a valid URL", name, raw)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not embed credentials in URL", name)
	}
	if requireTLS {
		if u.Scheme != "https" {
			return fmt.Errorf("%s must use https when TLS is required", name)
		}
		return nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s %q must use http or https scheme", name, raw)
	}
	return nil
}

func getStringDefault(getenv func(string) string, key, def string) string {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	return v
}

func getInt64DefaultStrict(getenv func(string) string, key string, def int64) (int64, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s %q must be a valid integer", key, raw)
	}
	return v, nil
}

func parseCSVLower(raw string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func parseKeyRingStrict(name, raw string) (map[string]string, error) {
	out := make(map[string]string)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return out, nil
	}
	for _, item := range strings.Split(trimmed, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		idx := strings.IndexByte(item, ':')
		if idx <= 0 || idx >= len(item)-1 {
			return nil, fmt.Errorf("%s contains malformed key entry (expected kid:secret)", name)
		}
		kid := strings.TrimSpace(item[:idx])
		val := strings.TrimSpace(item[idx+1:])
		if kid == "" || val == "" {
			return nil, fmt.Errorf("%s contains empty kid or secret", name)
		}
		if _, dup := out[kid]; dup {
			return nil, fmt.Errorf("%s contains duplicate key id %q", name, kid)
		}
		out[kid] = val
	}
	return out, nil
}
