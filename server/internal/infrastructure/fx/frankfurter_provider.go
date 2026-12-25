// Package fx provides isolated external Foreign Exchange (FX) reference rate adapters
// outside the billing domain package. The primary adapter integrates the official, free,
// keyless Frankfurter v2 REST API (https://api.frankfurter.dev/), supporting both
// blended reference rates (commercial indicative pricing) and official provider-specific
// reference rates (e.g. providers=ecb for tax accounting and Swiss turnover thresholds).
//
// Important: Frankfurter is a reference-rate API updated as underlying central banks
// publish observations — NOT a real-time interbank trading feed.
package fx

import (
	"bytes"
	"context"
	"crypto/tls"
	json "github.com/goccy/go-json"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
)

const (
	// DefaultFrankfurterBaseURL is the official, free, keyless Frankfurter v2 REST API host.
	DefaultFrankfurterBaseURL = "https://api.frankfurter.dev"

	// FrankfurterAPIVersion documents the Frankfurter API version consumed by this adapter.
	FrankfurterAPIVersion = "v2"

	// FrankfurterRoundingRule identifies exact rational-to-integer-micros half-up rounding (zero float64).
	FrankfurterRoundingRule = "half_up_integer_micros"

	fxRateMicrosScale         int64 = 1_000_000
	frankfurterMaxBodyBytes   int64 = 512 * 1024 // 512 KiB safety cap on JSON payload
	frankfurterDefaultTimeout       = 10 * time.Second
)

// FrankfurterConfig configures the Frankfurter v2 FX adapter.
// No API key or paid subscription is required.
type FrankfurterConfig struct {
	BaseURL    string
	HTTPClient *http.Client
	Timeout    time.Duration
	RequireTLS bool
	NowFn      func() time.Time
}

// FrankfurterProvider fetches reference FX rates from the Frankfurter v2 JSON API
// (`GET /v2/rates`, `GET /v2/rate/{base}/{quote}`) and converts all decimal rates into
// exact integer micros using arbitrary-precision math/big.Rat (zero float32/float64).
type FrankfurterProvider struct {
	baseURL    string
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewFrankfurterProvider constructs a validated FrankfurterProvider with strict TLS >= 1.2,
// redirect blocking, and bounded HTTP I/O.
func NewFrankfurterProvider(cfg FrankfurterConfig) (*FrankfurterProvider, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultFrankfurterBaseURL
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid Frankfurter FX base URL.", err)
	}
	if cfg.RequireTLS && parsed.Scheme != "https" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Frankfurter FX base URL must use HTTPS.", nil)
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Frankfurter FX base URL must use HTTP or HTTPS.", nil)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = frankfurterDefaultTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	nowFn := cfg.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	return &FrankfurterProvider{
		baseURL:    base,
		httpClient: client,
		nowFn:      nowFn,
	}, nil
}

// frankfurterV2Rate mirrors a single rate record in Frankfurter API v2.
// `/v2/rates` returns []frankfurterV2Rate; `/v2/rate/{base}/{quote}` returns frankfurterV2Rate.
// Providers uses billing_models.FXProviderAttribution directly so key, date, exact decimal rate,
// optional excluded flag, and any unknown optional provenance fields are preserved losslessly without float64.
type frankfurterV2Rate struct {
	Date      string                                 `json:"date"`
	Base      string                                 `json:"base"`
	Quote     string                                 `json:"quote"`
	Rate      json.Number                            `json:"rate"`
	Providers []billing_models.FXProviderAttribution `json:"providers,omitempty"`
}

// FetchRate fetches a default blended Frankfurter v2 rate with provider attribution enabled.
func (p *FrankfurterProvider) FetchRate(
	ctx context.Context,
	baseCurrency, quoteCurrency string,
	asOf time.Time,
) (billing_models.FXRateRecord, error) {
	return p.FetchRateWithOptions(ctx, baseCurrency, quoteCurrency, asOf, billing_models.FXFetchOptions{
		ProviderFilter:  "",
		ExpandProviders: true,
		Historical:      !asOf.IsZero(),
	})
}

// FetchRateWithOptions queries Frankfurter v2 for (baseCurrency -> quoteCurrency) at asOf
// using either default blended rates (ProviderFilter == "") or an official provider-specific
// feed (e.g. ProviderFilter == "ecb" -> `?providers=ecb`), with optional `?expand=providers`
// provenance attribution.
//
// Supported resolution strategies (strictly exact math/big.Rat, zero float64):
//   - Identity pair (base == quote): returns exact 1_000_000 micros without HTTP call.
//   - Direct v2 query: GET /v2/rates?base=<BASE>&quotes=<QUOTE>[&date=YYYY-MM-DD][&providers=<P>][&expand=providers]
//   - Automatic exact inversion when upstream returns the reverse pair (QUOTE -> BASE).
//   - Automatic exact cross-rate via EUR pivot (EUR -> QUOTE) / (EUR -> BASE) if a non-EUR pair
//     is not returned directly by a provider-specific feed (such as ECB which quotes against EUR).
func (p *FrankfurterProvider) FetchRateWithOptions(
	ctx context.Context,
	baseCurrency, quoteCurrency string,
	asOf time.Time,
	opts billing_models.FXFetchOptions,
) (billing_models.FXRateRecord, error) {
	base := strings.ToUpper(strings.TrimSpace(baseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(quoteCurrency))
	if !billing_models.IsSupportedCurrency(base) || !billing_models.IsSupportedCurrency(quote) {
		return billing_models.FXRateRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Supported base and quote currencies (EUR, GBP, CHF) are required.",
			nil,
		)
	}

	nowUTC := p.nowFn().UTC()
	if asOf.IsZero() {
		asOf = nowUTC
	} else {
		asOf = asOf.UTC()
	}
	asOfDate := asOf.Format("2006-01-02")

	if base == quote {
		return billing_models.FXRateRecord{
			BaseCurrency:    base,
			QuoteCurrency:   quote,
			RateMicros:      fxRateMicrosScale,
			EffectiveDate:   asOfDate,
			Source:          "identity",
			Provider:        billing_models.FXProviderIdentity,
			SeriesKey:       "IDENTITY." + base + "." + quote,
			IsBlended:       false,
			AttributionJSON: "[]",
			RetrievedAtMs:   nowUTC.UnixMilli(),
			RoundingRule:    FrankfurterRoundingRule,
		}, nil
	}

	provFilter := strings.ToLower(strings.TrimSpace(opts.ProviderFilter))
	if provFilter != "" && !isValidProviderFilter(provFilter) {
		return billing_models.FXRateRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Invalid FX provider filter.",
			nil,
		)
	}

	providerKey, sourceName, isBlended := resolveProviderIdentity(provFilter)
	dateParam := ""
	if opts.Historical {
		dateParam = asOfDate
	}

	records, endpointPath, err := p.queryV2Rates(ctx, base, []string{quote}, dateParam, provFilter, opts.ExpandProviders)
	if err != nil {
		return billing_models.FXRateRecord{}, err
	}

	// 1. Look for direct match (base -> quote) or exact inverse (quote -> base) in the returned v2 array.
	var (
		matchedRate   *big.Rat
		effectiveDate string
		attribution   []billing_models.FXProviderAttribution
		seriesKey     string
	)

	if rec, ok := findLatestMatchingRate(records, base, quote); ok {
		rat, errRat := parseStrictPositiveRational(rec.Rate.String())
		if errRat != nil {
			return billing_models.FXRateRecord{}, errRat
		}
		matchedRate = rat
		effectiveDate = strings.TrimSpace(rec.Date)
		attribution = extractAttribution(rec.Providers)
		seriesKey = buildSeriesKey(provFilter, endpointPath, base, quote)
	} else if invRec, ok := findLatestMatchingRate(records, quote, base); ok {
		invRat, errRat := parseStrictPositiveRational(invRec.Rate.String())
		if errRat != nil {
			return billing_models.FXRateRecord{}, errRat
		}
		matchedRate = new(big.Rat).Inv(invRat)
		effectiveDate = strings.TrimSpace(invRec.Date)
		attribution = extractAttribution(invRec.Providers)
		seriesKey = buildSeriesKey(provFilter, endpointPath, quote, base) + ":inv"
	} else if base != billing_models.CurrencyEUR && quote != billing_models.CurrencyEUR {
		// 2. Exact EUR-pivot cross-rate fallback: fetch EUR -> BASE,QUOTE in a single v2 call.
		crossRecords, crossPath, errCross := p.queryV2Rates(ctx, billing_models.CurrencyEUR, []string{base, quote}, dateParam, provFilter, opts.ExpandProviders)
		if errCross != nil {
			return billing_models.FXRateRecord{}, errCross
		}
		baseRec, hasBase := findLatestMatchingRate(crossRecords, billing_models.CurrencyEUR, base)
		quoteRec, hasQuote := findLatestMatchingRate(crossRecords, billing_models.CurrencyEUR, quote)
		if !hasBase || !hasQuote {
			return billing_models.FXRateRecord{}, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Frankfurter v2 response is missing required currency leg for cross conversion.",
				nil,
			)
		}
		baseRat, errBase := parseStrictPositiveRational(baseRec.Rate.String())
		if errBase != nil {
			return billing_models.FXRateRecord{}, errBase
		}
		quoteRat, errQuote := parseStrictPositiveRational(quoteRec.Rate.String())
		if errQuote != nil {
			return billing_models.FXRateRecord{}, errQuote
		}
		matchedRate = new(big.Rat).Quo(quoteRat, baseRat)
		effectiveDate = strings.TrimSpace(baseRec.Date)
		qDate := strings.TrimSpace(quoteRec.Date)
		if qDate != "" && (effectiveDate == "" || qDate < effectiveDate) {
			effectiveDate = qDate
		}
		attribution = mergeAttributions(extractAttribution(baseRec.Providers), extractAttribution(quoteRec.Providers))
		seriesKey = buildSeriesKey(provFilter, crossPath, billing_models.CurrencyEUR, base+"+"+quote) + ":cross"
	} else {
		return billing_models.FXRateRecord{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 response did not contain the requested currency pair.",
			nil,
		)
	}

	if errDate := validateEffectiveDateFormat(effectiveDate); errDate != nil {
		return billing_models.FXRateRecord{}, errDate
	}

	micros, errMicros := rationalToMicrosHalfUp(matchedRate)
	if errMicros != nil {
		return billing_models.FXRateRecord{}, errMicros
	}

	attrJSON := encodeAttributionJSON(attribution)

	return billing_models.FXRateRecord{
		BaseCurrency:    base,
		QuoteCurrency:   quote,
		RateMicros:      micros,
		EffectiveDate:   effectiveDate,
		Source:          sourceName,
		Provider:        providerKey,
		SeriesKey:       seriesKey,
		IsBlended:       isBlended,
		AttributionJSON: attrJSON,
		RetrievedAtMs:   nowUTC.UnixMilli(),
		RoundingRule:    FrankfurterRoundingRule,
	}, nil
}

// FetchSinglePair calls the dedicated Frankfurter v2 single-pair endpoint
// `GET /v2/rate/{base}/{quote}[?date=YYYY-MM-DD][&providers=<P>][&expand=providers]`
// and returns a normalized billing_models.FXRateRecord using exact math/big.Rat arithmetic.
func (p *FrankfurterProvider) FetchSinglePair(
	ctx context.Context,
	baseCurrency, quoteCurrency string,
	asOf time.Time,
	opts billing_models.FXFetchOptions,
) (billing_models.FXRateRecord, error) {
	base := strings.ToUpper(strings.TrimSpace(baseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(quoteCurrency))
	if !billing_models.IsSupportedCurrency(base) || !billing_models.IsSupportedCurrency(quote) {
		return billing_models.FXRateRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Supported base and quote currencies (EUR, GBP, CHF) are required.",
			nil,
		)
	}
	nowUTC := p.nowFn().UTC()
	if asOf.IsZero() {
		asOf = nowUTC
	} else {
		asOf = asOf.UTC()
	}
	if base == quote {
		return billing_models.FXRateRecord{
			BaseCurrency:    base,
			QuoteCurrency:   quote,
			RateMicros:      fxRateMicrosScale,
			EffectiveDate:   asOf.Format("2006-01-02"),
			Source:          "identity",
			Provider:        billing_models.FXProviderIdentity,
			SeriesKey:       "IDENTITY." + base + "." + quote,
			IsBlended:       false,
			AttributionJSON: "[]",
			RetrievedAtMs:   nowUTC.UnixMilli(),
			RoundingRule:    FrankfurterRoundingRule,
		}, nil
	}

	provFilter := strings.ToLower(strings.TrimSpace(opts.ProviderFilter))
	if provFilter != "" && !isValidProviderFilter(provFilter) {
		return billing_models.FXRateRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid FX provider filter.", nil)
	}

	q := url.Values{}
	if opts.Historical {
		q.Set("date", asOf.Format("2006-01-02"))
	}
	if provFilter != "" {
		q.Set("providers", provFilter)
	}
	if opts.ExpandProviders {
		q.Set("expand", "providers")
	}
	endpointPath := "/v2/rate/" + url.PathEscape(base) + "/" + url.PathEscape(quote)
	fullURL := p.baseURL + endpointPath
	if encoded := q.Encode(); encoded != "" {
		fullURL += "?" + encoded
	}

	body, err := p.doGet(ctx, fullURL)
	if err != nil {
		return billing_models.FXRateRecord{}, err
	}

	var rec frankfurterV2Rate
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if errDec := dec.Decode(&rec); errDec != nil {
		return billing_models.FXRateRecord{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 single-pair response is malformed JSON.",
			errDec,
		)
	}
	if strings.ToUpper(strings.TrimSpace(rec.Base)) != base || strings.ToUpper(strings.TrimSpace(rec.Quote)) != quote {
		return billing_models.FXRateRecord{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 single-pair response currency pair mismatch.",
			nil,
		)
	}
	if errDate := validateEffectiveDateFormat(rec.Date); errDate != nil {
		return billing_models.FXRateRecord{}, errDate
	}
	rat, errRat := parseStrictPositiveRational(rec.Rate.String())
	if errRat != nil {
		return billing_models.FXRateRecord{}, errRat
	}
	micros, errMicros := rationalToMicrosHalfUp(rat)
	if errMicros != nil {
		return billing_models.FXRateRecord{}, errMicros
	}

	providerKey, sourceName, isBlended := resolveProviderIdentity(provFilter)
	return billing_models.FXRateRecord{
		BaseCurrency:    base,
		QuoteCurrency:   quote,
		RateMicros:      micros,
		EffectiveDate:   strings.TrimSpace(rec.Date),
		Source:          sourceName,
		Provider:        providerKey,
		SeriesKey:       buildSeriesKey(provFilter, endpointPath, base, quote),
		IsBlended:       isBlended,
		AttributionJSON: encodeAttributionJSON(extractAttribution(rec.Providers)),
		RetrievedAtMs:   nowUTC.UnixMilli(),
		RoundingRule:    FrankfurterRoundingRule,
	}, nil
}

func (p *FrankfurterProvider) queryV2Rates(
	ctx context.Context,
	base string,
	quotes []string,
	dateStr string,
	providerFilter string,
	expandProviders bool,
) ([]frankfurterV2Rate, string, error) {
	q := url.Values{}
	q.Set("base", base)
	if len(quotes) > 0 {
		q.Set("quotes", strings.Join(quotes, ","))
	}
	if dateStr != "" {
		q.Set("date", dateStr)
	}
	if providerFilter != "" {
		q.Set("providers", providerFilter)
	}
	if expandProviders {
		q.Set("expand", "providers")
	}

	endpointPath := "/v2/rates"
	fullURL := p.baseURL + endpointPath + "?" + q.Encode()

	body, err := p.doGet(ctx, fullURL)
	if err != nil {
		return nil, endpointPath, err
	}

	records, errParse := parseV2RatesPayload(body)
	if errParse != nil {
		return nil, endpointPath, errParse
	}
	return records, endpointPath, nil
}

func (p *FrankfurterProvider) doGet(ctx context.Context, fullURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Failed to construct Frankfurter v2 FX request.",
			err,
		)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "numan-backend-billing-fx/2.0")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Msg("frankfurter_fx_http_request_failed")
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX provider request failed.",
			err,
		)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX provider attempted an unexpected HTTP redirect.",
			nil,
		)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX provider returned non-200 HTTP status.",
			nil,
		)
	}

	limited := io.LimitReader(resp.Body, frankfurterMaxBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Failed to read Frankfurter v2 FX response.",
			err,
		)
	}
	if int64(len(body)) > frankfurterMaxBodyBytes {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX response exceeded safety size limit.",
			nil,
		)
	}
	return body, nil
}

// parseV2RatesPayload strictly parses a Frankfurter v2 JSON array of rate objects
// (or a single rate object when returned directly) using json.Number to preserve exact decimals.
func parseV2RatesPayload(body []byte) ([]frankfurterV2Rate, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX response body is empty.",
			nil,
		)
	}

	switch trimmed[0] {
	case '[':
		var items []frankfurterV2Rate
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&items); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Frankfurter v2 FX JSON array is malformed.",
				err,
			)
		}
		if len(items) == 0 {
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Frankfurter v2 FX response contained no rate entries.",
				nil,
			)
		}
		return items, nil

	case '{':
		var single frankfurterV2Rate
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&single); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Frankfurter v2 FX JSON object is malformed.",
				err,
			)
		}
		if single.Base == "" || single.Quote == "" || single.Rate == "" {
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeBillingFXRateUnavailable,
				"Frankfurter v2 FX response missing required fields (base/quote/rate).",
				nil,
			)
		}
		return []frankfurterV2Rate{single}, nil

	default:
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX response has unexpected JSON root token.",
			nil,
		)
	}
}

func findLatestMatchingRate(records []frankfurterV2Rate, base, quote string) (frankfurterV2Rate, bool) {
	var (
		best  frankfurterV2Rate
		found bool
	)
	for _, r := range records {
		if strings.ToUpper(strings.TrimSpace(r.Base)) != base || strings.ToUpper(strings.TrimSpace(r.Quote)) != quote {
			continue
		}
		d := strings.TrimSpace(r.Date)
		if !found || d >= strings.TrimSpace(best.Date) {
			best = r
			found = true
		}
	}
	return best, found
}

func resolveProviderIdentity(providerFilter string) (providerKey, sourceName string, isBlended bool) {
	switch strings.ToLower(strings.TrimSpace(providerFilter)) {
	case "":
		return billing_models.FXProviderFrankfurterBlended, "frankfurter", true
	case "ecb":
		return billing_models.FXProviderFrankfurterECB, "ecb", false
	default:
		return "frankfurter_v2_" + providerFilter, providerFilter, false
	}
}

func buildSeriesKey(providerFilter, endpointPath, base, quote string) string {
	mode := "blended"
	if providerFilter != "" {
		mode = providerFilter
	}
	return "frankfurter:" + FrankfurterAPIVersion + ":" + mode + ":" + endpointPath + ":" + base + "/" + quote
}

func isValidProviderFilter(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func extractAttribution(items []billing_models.FXProviderAttribution) []billing_models.FXProviderAttribution {
	if len(items) == 0 {
		return nil
	}
	out := make([]billing_models.FXProviderAttribution, 0, len(items))
	for _, it := range items {
		k := strings.TrimSpace(it.Key)
		r := strings.TrimSpace(it.Rate)
		if k == "" || r == "" {
			continue
		}
		cp := billing_models.FXProviderAttribution{
			Key:  k,
			Date: strings.TrimSpace(it.Date),
			Rate: r,
		}
		if it.Excluded != nil {
			b := *it.Excluded
			cp.Excluded = &b
		}
		if len(it.Extra) > 0 {
			cp.Extra = make(map[string]json.RawMessage, len(it.Extra))
			for ek, ev := range it.Extra {
				rawCopy := make(json.RawMessage, len(ev))
				copy(rawCopy, ev)
				cp.Extra[ek] = rawCopy
			}
		}
		out = append(out, cp)
	}
	return out
}

func mergeAttributions(a, b []billing_models.FXProviderAttribution) []billing_models.FXProviderAttribution {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]billing_models.FXProviderAttribution, 0, len(a)+len(b))
	for _, it := range append(append([]billing_models.FXProviderAttribution(nil), a...), b...) {
		raw, err := json.Marshal(it)
		id := it.Key + "|" + it.Date + "|" + it.Rate
		if err == nil {
			id = string(raw)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, it)
	}
	return out
}

func encodeAttributionJSON(items []billing_models.FXProviderAttribution) string {
	if len(items) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func validateEffectiveDateFormat(dateStr string) error {
	trimmed := strings.TrimSpace(dateStr)
	if trimmed == "" {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX observation date is missing.",
			nil,
		)
	}
	if _, err := time.Parse("2006-01-02", trimmed); err != nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Frankfurter v2 FX observation date is malformed.",
			err,
		)
	}
	return nil
}

// parseStrictPositiveRational parses an exact decimal string (e.g. "0.8523", "1.0801")
// into a strictly positive *big.Rat without ever using float32 or float64.
func parseStrictPositiveRational(raw string) (*big.Rat, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate value is empty.",
			nil,
		)
	}
	rat, ok := new(big.Rat).SetString(trimmed)
	if !ok || rat == nil || rat.Sign() <= 0 {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate value must be a strictly positive exact decimal.",
			nil,
		)
	}
	return rat, nil
}

// rationalToMicrosHalfUp scales an exact positive rational rate by 1_000_000 and rounds half-up
// into int64 micros without floating-point arithmetic, rejecting overflow or non-positive results.
func rationalToMicrosHalfUp(r *big.Rat) (int64, error) {
	if r == nil || r.Sign() <= 0 {
		return 0, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate must be strictly positive.",
			nil,
		)
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(fxRateMicrosScale, 1))
	num := new(big.Int).Set(scaled.Num())
	den := new(big.Int).Set(scaled.Denom())

	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	twoRem := new(big.Int).Lsh(rem, 1)
	if twoRem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() || q.Cmp(big.NewInt(math.MaxInt64)) > 0 {
		return 0, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"FX rate overflows int64 micros precision.",
			nil,
		)
	}
	micros := q.Int64()
	if micros <= 0 {
		return 0, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeBillingFXRateUnavailable,
			"Rounded FX rate underflowed to zero.",
			nil,
		)
	}
	return micros, nil
}
