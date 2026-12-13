package domain

import "strings"

// disposableEmailDomains regroupe les domaines d'emails jetables courants bloqués à l'inscription.
var disposableEmailDomains = map[string]struct{}{
	"10minutemail.com":       {},
	"10minutemail.net":       {},
	"burnermail.io":          {},
	"dispostable.com":        {},
	"dropmail.me":            {},
	"emailondeck.com":        {},
	"fakeinbox.com":          {},
	"getairmail.com":         {},
	"getnada.com":            {},
	"grr.la":                 {},
	"guerrillamail.biz":      {},
	"guerrillamail.com":      {},
	"guerrillamail.de":       {},
	"guerrillamail.net":      {},
	"guerrillamail.org":      {},
	"guerrillamailblock.com": {},
	"harakirimail.com":       {},
	"inboxbear.com":          {},
	"jetable.org":            {},
	"mailcatch.com":          {},
	"maildrop.cc":            {},
	"mailinator.com":         {},
	"mailnesia.com":          {},
	"mintemail.com":          {},
	"mohmal.com":             {},
	"mytemp.email":           {},
	"mytrashmail.com":        {},
	"nada.email":             {},
	"sharklasers.com":        {},
	"spam4.me":               {},
	"spambox.us":             {},
	"spamgourmet.com":        {},
	"temp-mail.io":           {},
	"temp-mail.org":          {},
	"tempail.com":            {},
	"tempmail.com":           {},
	"tempmail.net":           {},
	"tempmailo.com":          {},
	"throwawaymail.com":      {},
	"tmpmail.net":            {},
	"tmpmail.org":            {},
	"trashmail.com":          {},
	"trashmail.de":           {},
	"trashmail.me":           {},
	"trashmail.net":          {},
	"yopmail.com":            {},
	"yopmail.fr":             {},
	"yopmail.net":            {},
}

var gmailDotFoldDomains = map[string]string{
	"gmail.com":      "gmail.com",
	"googlemail.com": "gmail.com",
}

// NormalizeCanonicalEmail produit la représentation canonique d'une adresse email :
// trim, minuscules, suppression des "+alias", normalisation des points et googlemail.com -> gmail.com.
func NormalizeCanonicalEmail(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	atIdx := strings.LastIndexByte(trimmed, '@')
	if atIdx <= 0 || atIdx == len(trimmed)-1 {
		return trimmed
	}

	local := trimmed[:atIdx]
	domainPart := trimmed[atIdx+1:]

	if plusIdx := strings.IndexByte(local, '+'); plusIdx >= 0 {
		local = local[:plusIdx]
	}

	if canonicalDomain, isGmail := gmailDotFoldDomains[domainPart]; isGmail {
		local = strings.ReplaceAll(local, ".", "")
		domainPart = canonicalDomain
	}

	return local + "@" + domainPart
}

// IsDisposableEmailDomain indique si le domaine de l'adresse email appartient
// à un fournisseur d'emails jetables courant (y compris ses sous-domaines).
func IsDisposableEmailDomain(rawEmail string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(rawEmail))
	atIdx := strings.LastIndexByte(trimmed, '@')
	if atIdx <= 0 || atIdx == len(trimmed)-1 {
		return false
	}
	domainPart := trimmed[atIdx+1:]
	if _, blocked := disposableEmailDomains[domainPart]; blocked {
		return true
	}
	for dotIdx := strings.IndexByte(domainPart, '.'); dotIdx >= 0 && dotIdx < len(domainPart)-1; dotIdx = strings.IndexByte(domainPart, '.') {
		domainPart = domainPart[dotIdx+1:]
		if _, blocked := disposableEmailDomains[domainPart]; blocked {
			return true
		}
	}
	return false
}

// NormalizePhoneE164 normalise un numéro E.164 en supprimant les espaces et séparateurs courants.
func NormalizePhoneE164(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c == '+' && b.Len() == 0 {
			b.WriteByte(c)
			continue
		}
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	return b.String()
}
