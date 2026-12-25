package compliance_models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"strings"
)

type clientMetaContextKey struct{}

// ClientMeta captures network origin metadata extracted at the HTTP edge for LCEN Décret 2021-1362
// technical logging and CNIL Délib. 2021-122 vault access auditing.
type ClientMeta struct {
	IP            string
	SourcePort    int
	UserAgentHash string
}

// WithClientMeta stores network client metadata on ctx.
func WithClientMeta(ctx context.Context, meta ClientMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, clientMetaContextKey{}, meta)
}

// ClientMetaFromContext retrieves network client metadata from ctx.
// Falls back to "0.0.0.0" / port 0 for internal background jobs or tests without HTTP edge context.
func ClientMetaFromContext(ctx context.Context) ClientMeta {
	if ctx != nil {
		if meta, ok := ctx.Value(clientMetaContextKey{}).(ClientMeta); ok {
			if meta.IP == "" {
				meta.IP = "0.0.0.0"
			}
			return meta
		}
	}
	return ClientMeta{IP: "0.0.0.0", SourcePort: 0}
}

// NormalizeClientIP validates and canonicalizes an IP address string for PostgreSQL INET storage.
func NormalizeClientIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "0.0.0.0"
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return addr.Unmap().String()
	}
	if addrPort, err := netip.ParseAddrPort(trimmed); err == nil {
		return addrPort.Addr().Unmap().String()
	}
	return "0.0.0.0"
}

// HashUserAgent hashes the raw User-Agent header with SHA-256 to avoid storing raw browser PII.
func HashUserAgent(ua string) string {
	trimmed := strings.TrimSpace(ua)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	var hexBuf [64]byte
	hex.Encode(hexBuf[:], sum[:])
	return string(hexBuf[:])
}
