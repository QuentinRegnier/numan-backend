package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/config"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/ingestclient"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/registry"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/server"
)

func main() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		bootstrapLogger := observability.NewLogger(os.Stdout, "error")
		bootstrapLogger.Error("payment_config_invalid", "error", err.Error())
		os.Exit(1)
	}

	logger := observability.NewLogger(os.Stdout, cfg.LogLevel)
	metrics := observability.NewMetrics()

	paySrv, err := buildPaymentServer(cfg, logger, metrics)
	if err != nil {
		logger.Error("payment_service_init_failed", "error", err.Error())
		os.Exit(1)
	}

	mainSrv := newHTTPServer(cfg.Port, paySrv.Handler(), cfg.HTTPTimeout)
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", metrics.Handler())
	metricsSrv := &http.Server{
		Addr:              ":" + cfg.MetricsPort,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("metrics_server_stopped_with_error", "metrics_port", cfg.MetricsPort, "error", err.Error())
		}
	}()

	srvErrCh := make(chan error, 1)
	go func() {
		logger.Info("payment_service_started", "config", cfg.SafeSummary())
		if err := mainSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
		close(srvErrCh)
	}()

	select {
	case err := <-srvErrCh:
		if err != nil {
			logger.Error("payment_http_server_fatal_error", "error", err.Error())
			os.Exit(1)
		}
	case <-sigCtx.Done():
		paySrv.MarkShuttingDown()
		logger.Info("payment_shutdown_started", "drain_ms", cfg.ShutdownDrain.Milliseconds())
		if cfg.ShutdownDrain > 0 {
			time.Sleep(cfg.ShutdownDrain)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		if err := mainSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("http_server_forced_shutdown", "error", err.Error())
		}
		cancel()

		metricsCtx, metricsCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := metricsSrv.Shutdown(metricsCtx); err != nil {
			logger.Warn("metrics_server_forced_shutdown", "error", err.Error())
		}
		metricsCancel()
		logger.Info("payment_service_stopped")
	}
}

func buildPaymentServer(cfg *config.Config, logger *observability.Logger, metrics *observability.Metrics) (*server.PaymentServer, error) {
	hasher, err := iban.NewHasher(cfg.IBANHashPepper, cfg.IBANHashVersion)
	if err != nil {
		return nil, fmt.Errorf("init iban hasher: %w", err)
	}

	outboundTransport := http.DefaultTransport.(*http.Transport).Clone()
	outboundTransport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	pspHTTPClient := &http.Client{
		Timeout:   cfg.HTTPTimeout,
		Transport: outboundTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	gateways := make(map[string]gateway.PaymentGateway, len(cfg.EnabledProviders))
	for _, provider := range cfg.EnabledProviders {
		switch provider {
		case contract.ProviderMock:
			gw, err := gateway.NewMockGateway(cfg.Mock.WebhookSecretActive, cfg.Mock.WebhookSecretPrevious, hasher)
			if err != nil {
				return nil, fmt.Errorf("init mock gateway: %w", err)
			}
			gateways[contract.ProviderMock] = gw
		case contract.ProviderGoCardless:
			gw, err := gateway.NewGoCardlessAdapter(
				cfg.GoCardless.BaseURL,
				cfg.GoCardless.APIToken,
				cfg.GoCardless.WebhookSecretActive,
				cfg.GoCardless.WebhookSecretPrevious,
				pspHTTPClient,
				hasher,
			)
			if err != nil {
				return nil, fmt.Errorf("init gocardless gateway: %w", err)
			}
			gateways[contract.ProviderGoCardless] = gw
		case contract.ProviderMollie:
			gw, err := gateway.NewMollieAdapter(
				cfg.Mollie.BaseURL,
				cfg.Mollie.APIKey,
				cfg.Mollie.WebhookSecretActive,
				cfg.Mollie.WebhookSecretPrevious,
				pspHTTPClient,
				hasher,
			)
			if err != nil {
				return nil, fmt.Errorf("init mollie gateway: %w", err)
			}
			gateways[contract.ProviderMollie] = gw
		case contract.ProviderNovalnet:
			gw, err := gateway.NewNovalnetAdapter(
				cfg.Novalnet.BaseURL,
				cfg.Novalnet.APIKey,
				cfg.Novalnet.TariffID,
				cfg.Novalnet.WebhookSecretActive,
				cfg.Novalnet.WebhookSecretPrevious,
				pspHTTPClient,
				hasher,
			)
			if err != nil {
				return nil, fmt.Errorf("init novalnet gateway: %w", err)
			}
			gw.SetProductActivationKey(cfg.Novalnet.ProductActivationKey)
			gateways[contract.ProviderNovalnet] = gw
		default:
			return nil, fmt.Errorf("unsupported provider %q", provider)
		}
	}

	reg, err := registry.NewGatewayRegistry(cfg.ActiveProvider, gateways)
	if err != nil {
		return nil, fmt.Errorf("init gateway registry: %w", err)
	}

	cmdVerifier, err := auth.NewVerifier(cfg.CmdHMACKeys, cfg.ClockSkew, auth.DefaultMaxNonceEntries)
	if err != nil {
		return nil, fmt.Errorf("init direction-1 HMAC verifier: %w", err)
	}

	ingestSigner, err := auth.NewSigner(cfg.IngestHMACActiveKeyID, cfg.ActiveIngestSecret())
	if err != nil {
		return nil, fmt.Errorf("init direction-2 HMAC signer: %w", err)
	}

	ingClient, err := ingestclient.NewClient(cfg.PaymentIngestURL, ingestSigner, cfg.HTTPTimeout, cfg.InternalTLSCAFile)
	if err != nil {
		return nil, fmt.Errorf("init ingest client: %w", err)
	}

	return server.New(server.Options{
		Registry:            reg,
		CmdVerifier:         cmdVerifier,
		IngestClient:        ingClient,
		Logger:              logger,
		Metrics:             metrics,
		MaxCmdBodyBytes:     cfg.MaxCmdBodyBytes,
		MaxWebhookBodyBytes: cfg.MaxWebhookBodyBytes,
		HealthTimeout:       cfg.HealthTimeout,
	})
}

func newHTTPServer(port string, handler http.Handler, upstreamTimeout time.Duration) *http.Server {
	rwTimeout := upstreamTimeout + 15*time.Second
	if rwTimeout < 30*time.Second {
		rwTimeout = 30 * time.Second
	}
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       rwTimeout,
		WriteTimeout:      rwTimeout,
		IdleTimeout:       120 * time.Second,
	}
}
