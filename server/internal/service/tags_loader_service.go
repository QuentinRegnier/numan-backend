package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/kljensen/snowball"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

var asciiTranslitPool = sync.Pool{
	New: func() any {
		return transform.Chain(
			norm.NFD,
			runes.Remove(runes.In(unicode.Mn)),
			norm.NFC,
		)
	},
}

// ############################################################################
// # NORMALISATION ET CANONICALISATION DES HASHTAGS
// ############################################################################

func isASCIIAlnumOrUnderscore(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// NormalizeHashtag applique la normalisation lexicale stricte.
// Opérations:
// 1. Suppression des caractères non-alphanumériques en bordure
// 2. Translittération des caractères accentués vers l'ASCII le plus proche
// 3. Conversion en minuscules
func NormalizeHashtag(ctx context.Context, rawHashtag string) string {
	if rawHashtag == "" {
		return ""
	}

	// Fast-path ASCII pur (95%+ des hashtags) : 0 allocation pour les tags déjà minuscules,
	// aucune instanciation de transform.Chain(norm.NFD, ..., norm.NFC).
	isASCII := true
	for i := 0; i < len(rawHashtag); i++ {
		if rawHashtag[i] >= 0x80 {
			isASCII = false
			break
		}
	}
	if isASCII {
		start := 0
		end := len(rawHashtag)
		for start < end && !isASCIIAlnumOrUnderscore(rawHashtag[start]) {
			start++
		}
		for end > start && !isASCIIAlnumOrUnderscore(rawHashtag[end-1]) {
			end--
		}
		if start == end {
			return ""
		}
		trimmed := rawHashtag[start:end]
		hasUpper := false
		for i := 0; i < len(trimmed); i++ {
			if trimmed[i] >= 'A' && trimmed[i] <= 'Z' {
				hasUpper = true
				break
			}
		}
		if !hasUpper {
			return trimmed
		}
		var stack [64]byte
		var buf []byte
		if len(trimmed) <= len(stack) {
			buf = stack[:len(trimmed)]
		} else {
			buf = make([]byte, len(trimmed))
		}
		for i := 0; i < len(trimmed); i++ {
			b := trimmed[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		return string(buf)
	}

	// Étape 1 : Nettoyage des bordures (Trim)
	trimmedHashtag := strings.TrimFunc(rawHashtag, func(char rune) bool {
		return !unicode.IsLetter(char) && !unicode.IsDigit(char) && char != '_'
	})

	if trimmedHashtag == "" {
		return ""
	}

	// Étape 2 : Translittération (ex: "é" -> "e", "ç" -> "c")
	transliteratedHashtag := transliterateToASCII(ctx, trimmedHashtag)

	// Étape 3 : Minuscules
	return strings.ToLower(transliteratedHashtag)
}

// transliterateToASCII convertit les caractères accentués vers leurs équivalents ASCII purs.
// Méthode : Décomposition NFD -> Suppression des diacritiques (Catégorie Unicode Mn) -> Recomposition NFC.
func transliterateToASCII(c context.Context, inputString string) string {
	tr := asciiTranslitPool.Get().(transform.Transformer)
	tr.Reset()
	cleanString, _, err := transform.String(tr, inputString)
	asciiTranslitPool.Put(tr)
	if err != nil {
		numan_log.Warn(c).Err(err).Str("input", inputString).Msg("hashtag_transliteration_failed")
		return inputString
	}
	return cleanString
}

// StemHashtagWithLang extrait la racine morphologique du mot (Stemming) selon la langue du post.
// Utilise le dictionnaire Snowball correspondant (french, english, spanish, etc.) ou fallback sans stemming.
func StemHashtagWithLang(normalizedHashtag string, lang int) string {
	if normalizedHashtag == "" {
		return ""
	}
	snowballLang := variables.SnowballLanguageForCode(lang)
	if snowballLang == "" {
		return normalizedHashtag
	}
	stemmedWord, err := snowball.Stem(normalizedHashtag, snowballLang, true)
	if err != nil || stemmedWord == "" {
		return normalizedHashtag
	}
	return stemmedWord
}

// ############################################################################
// # GESTION COMMUNAUTAIRE DES TAGS & QUARANTAINE COLD-START
// ############################################################################

// ResolveCanonicalTag interroge le dictionnaire de canonicalisation par langue (avec fallback global)
// sans enregistrer automatiquement un tag non vérifié dans les tags actifs.
func ResolveCanonicalTag(ctx context.Context, rawTag string, lang ...int) string {
	cleanInput := NormalizeHashtag(ctx, rawTag)
	if cleanInput == "" {
		return ""
	}
	resolvedLang := variables.DefaultContentLanguage
	if len(lang) > 0 {
		resolvedLang = variables.NormalizeLangForCache(lang[0])
	}

	if redis.HashtagCanon.IsReady() {
		if canonicalSlug, err := redis.HashtagCanon.HGet(ctx, variables.HashtagCanonSubKey(resolvedLang), cleanInput); err == nil && canonicalSlug != "" {
			return canonicalSlug
		}
		if canonicalSlug, err := redis.HashtagCanon.HGet(ctx, "map", cleanInput); err == nil && canonicalSlug != "" {
			return canonicalSlug
		}
	}
	return cleanInput
}

// GetTagFromKeywordWithLang résout le slug canonique d'un hashtag dans une langue donnée.
// Pour contrer la pollution Cold-Start (fautes de frappe uniques ou spam d'un seul auteur),
// lorsqu'un contributorID > 0 est fourni, le nouveau tag passe par une quarantaine 24h
// (seuil: variables.TagQuarantineMinAuthors auteurs distincts) avant d'intégrer tags:active:{lang}.
func GetTagFromKeywordWithLang(ctx context.Context, userInput string, lang int, contributorID int64) (string, bool) {
	cleanInput := NormalizeHashtag(ctx, userInput)
	if cleanInput == "" {
		return "", false
	}
	normLang := variables.NormalizeLangForCache(lang)

	// Les auto-tags auteurs ("user_123") et tags VIP repost ("user:123") ne doivent jamais polluer le dictionnaire public de hashtags
	if strings.HasPrefix(cleanInput, variables.AuthorTagPrefix) || strings.HasPrefix(cleanInput, variables.VIPRepostTagPrefix) {
		return cleanInput, true
	}

	// 1. Vérification dans le dictionnaire Redis des fautes de frappe par langue (L1)
	if redis.HashtagCanon.IsReady() {
		if canonicalSlug, err := redis.HashtagCanon.HGet(ctx, variables.HashtagCanonSubKey(normLang), cleanInput); err == nil && canonicalSlug != "" {
			return canonicalSlug, true
		}
		if canonicalSlug, err := redis.HashtagCanon.HGet(ctx, "map", cleanInput); err == nil && canonicalSlug != "" {
			return canonicalSlug, true
		}
	}

	// 2. Si le tag est déjà actif dans cette langue, on le retourne immédiatement
	activeSubKey := variables.ActiveTagsSubKey(normLang)
	if redis.Tags.IsReady() {
		if isActive, err := redis.Tags.SIsMember(ctx, activeSubKey, cleanInput); err == nil && isActive {
			return cleanInput, true
		}
	}

	// 3. Quarantaine Cold-Start si contributorID > 0 (seuil TagQuarantineMinAuthors > 1)
	if contributorID > 0 && redis.TagQuarantine.IsReady() {
		quarantineSubKey := fmt.Sprintf("%d:%s", normLang, cleanInput)
		if errAdd := redis.TagQuarantine.SAdd(ctx, quarantineSubKey, contributorID); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Str("tag", cleanInput).Int(numan_log.LogKeyLang, normLang).Int64("contributor_id", contributorID).Msg("tag_quarantine_add_failed")
		}
		if errTTL := redis.TagQuarantine.RefreshTTL(ctx, quarantineSubKey); errTTL != nil {
			numan_log.Warn(ctx).Err(errTTL).Dep(numan_log.DepRedis).Str("tag", cleanInput).Int(numan_log.LogKeyLang, normLang).Msg("tag_quarantine_ttl_refresh_failed")
		}
		distinctAuthors, errCard := redis.TagQuarantine.SCard(ctx, quarantineSubKey)
		if errCard == nil && int(distinctAuthors) < variables.TagQuarantineMinAuthors {
			// Le tag est utilisable sur le post mais reste en quarantaine vis-à-vis de tags:active et de l'autocomplétion globale
			return cleanInput, true
		}
	}

	// 4. Promotion dans les tags actifs de la langue (et clé legacy "active" pour rétrocompatibilité)
	if redis.Tags.IsReady() {
		if err := redis.Tags.SAdd(ctx, activeSubKey, cleanInput); err != nil {
			numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).Str("tag", cleanInput).Int(numan_log.LogKeyLang, normLang).Msg("tag_active_add_failed")
			return "", false
		}
		if errLegacy := redis.Tags.SAdd(ctx, "active", cleanInput); errLegacy != nil {
			numan_log.Warn(ctx).Err(errLegacy).Dep(numan_log.DepRedis).Str("tag", cleanInput).Msg("tag_active_legacy_add_failed")
		}
	}
	if redis.TagsLex.IsReady() {
		if errLex := redis.TagsLex.ZAddLex(ctx, variables.ActiveTagsLexSubKey(normLang), cleanInput); errLex != nil {
			numan_log.Warn(ctx).Err(errLex).Dep(numan_log.DepRedis).Str("tag", cleanInput).Int(numan_log.LogKeyLang, normLang).Msg("tag_lex_index_failed")
		}
		if errLexLegacy := redis.TagsLex.ZAddLex(ctx, "active", cleanInput); errLexLegacy != nil {
			numan_log.Warn(ctx).Err(errLexLegacy).Dep(numan_log.DepRedis).Str("tag", cleanInput).Msg("tag_lex_legacy_index_failed")
		}
	}

	return cleanInput, true
}

// NormalizeTagForBatch normalise un hashtag brut pour la résolution en lot (contributorID == 0).
// Retourne isAutoTag=true pour les auto-tags ("user_", "user:") qui ne nécessitent aucun appel Redis.
func NormalizeTagForBatch(ctx context.Context, userInput string) (cleanInput string, isAutoTag bool, ok bool) {
	cleanInput = NormalizeHashtag(ctx, userInput)
	if cleanInput == "" {
		return "", false, false
	}
	if strings.HasPrefix(cleanInput, variables.AuthorTagPrefix) || strings.HasPrefix(cleanInput, variables.VIPRepostTagPrefix) {
		return cleanInput, true, true
	}
	return cleanInput, false, true
}

// ResolveTagFromPreloaded applique la précédence exacte de GetTagFromKeywordWithLang (contributorID == 0)
// à partir d'un TagLookupResult préchargé en pipeline.
func ResolveTagFromPreloaded(cleanInput string, res redis.TagLookupResult) (slug string, needPromote bool) {
	if res.CanonLang != "" {
		return res.CanonLang, false
	}
	if res.CanonGlobal != "" {
		return res.CanonGlobal, false
	}
	if res.IsActive {
		return cleanInput, false
	}
	return cleanInput, true
}

// ResolveTagsFromKeywordsBatch résout en 1 seul pipeline Redis (+ 1 pipeline de promotion si nécessaire)
// un lot de couples uniques (langue normalisée, tag normalisé) avec la sémantique exacte de
// GetTagFromKeywordWithLang(ctx, tag, lang, 0).
func ResolveTagsFromKeywordsBatch(ctx context.Context, reqs []redis.TagLookupRequest) map[redis.TagLookupRequest]string {
	resolved := make(map[redis.TagLookupRequest]string, len(reqs))
	if len(reqs) == 0 {
		return resolved
	}
	results := redis.BatchLookupTags(ctx, reqs)
	var promotions []redis.TagLookupRequest
	for i, req := range reqs {
		slug, needPromote := ResolveTagFromPreloaded(req.CleanTag, results[i])
		resolved[req] = slug
		if needPromote {
			promotions = append(promotions, req)
		}
	}
	if len(promotions) > 0 {
		redis.BatchPromoteActiveTags(ctx, promotions)
	}
	return resolved
}
