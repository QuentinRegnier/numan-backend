package attestation_service

import (
	"context"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const cloudflareTurnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// HTTPCloudflareTurnstileVerifier implémente WebTurnstileVerifier via l'API officielle Cloudflare Turnstile.
type HTTPCloudflareTurnstileVerifier struct {
	VerifyURL  string
	SecretKey  string
	HTTPClient *http.Client
}

// NewHTTPCloudflareTurnstileVerifierFromEnv initialise le client Turnstile depuis les variables d'environnement.
func NewHTTPCloudflareTurnstileVerifierFromEnv() *HTTPCloudflareTurnstileVerifier {
	verifyURL := cloudflareTurnstileVerifyURL
	if custom := strings.TrimSpace(os.Getenv("CLOUDFLARE_TURNSTILE_VERIFY_URL")); custom != "" {
		verifyURL = custom
	}
	return &HTTPCloudflareTurnstileVerifier{
		VerifyURL:  verifyURL,
		SecretKey:  strings.TrimSpace(os.Getenv("CLOUDFLARE_TURNSTILE_SECRET_KEY")),
		HTTPClient: &http.Client{Timeout: variables.AttestationHTTPTimeout},
	}
}

type turnstileSiteVerifyResp struct {
	Success    bool     `json:"success"`
	ErrorCodes []string `json:"error-codes"`
	Hostname   string   `json:"hostname"`
	Action     string   `json:"action"`
}

// VerifyToken valide un jeton Cloudflare Turnstile auprès de `/turnstile/v0/siteverify`.
func (v *HTTPCloudflareTurnstileVerifier) VerifyToken(ctx context.Context, token, remoteIP string) error {
	cleanTok := strings.TrimSpace(token)
	if cleanTok == "" {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Jeton anti-bot Cloudflare Turnstile manquant.", nil)
	}
	if strings.TrimSpace(v.SecretKey) == "" {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Service Cloudflare Turnstile non configuré.", numan_error.New("missing CLOUDFLARE_TURNSTILE_SECRET_KEY"))
	}

	form := url.Values{}
	form.Set("secret", v.SecretKey)
	form.Set("response", cleanTok)
	if ip := strings.TrimSpace(remoteIP); ip != "" {
		form.Set("remoteip", ip)
	}

	targetURL := v.VerifyURL
	if targetURL == "" {
		targetURL = cloudflareTurnstileVerifyURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return numan_error.NewInternal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := v.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: variables.AttestationHTTPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Échec de vérification Cloudflare Turnstile.", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "La vérification anti-bot a échoué.", numan_error.Errorf("turnstile status %d", resp.StatusCode))
	}

	var parsed turnstileSiteVerifyResp
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return numan_error.NewInternal(err)
	}
	if !parsed.Success {
		return numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "La vérification anti-bot Cloudflare Turnstile a été refusée.", numan_error.Errorf("turnstile error_codes: %v", parsed.ErrorCodes))
	}
	return nil
}
