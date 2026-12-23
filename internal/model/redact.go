package model

import (
	"regexp"
	"strings"
	"unicode"
)

// redactedMarker stands in for a credential stripped from upstream text.
const redactedMarker = "[redacted]"

// credentialScheme matches a credential named by its scheme: whatever follows
// Bearer, Token or Basic up to the next separator, whatever its length or shape.
var credentialScheme = regexp.MustCompile(`(?i)\b(bearer|token|basic)[ \t]+[^\s\[\]"'<>,;(){}]+`)

// credentialField matches a credential named by the header that carries it,
// whichever case or separator the upstream used. A provider that echoes the
// request in its error body names the key by these.
var credentialField = regexp.MustCompile(`(?i)\b(x-api-key|api-key|x-goog-api-key|x-amz-security-token)\s*[:=]\s*["']?[^\s\[\]"'<>,;(){}&]+`)

// authorizationField is credentialField for the one header whose value has
// a scheme of its own: the scheme word is kept and the credential after it
// is what goes, so "Bearer [redacted]" stays the shape the legacy tests read.
var authorizationField = regexp.MustCompile(`(?i)\b(authorization)\s*[:=]\s*["']?(?:(bearer|token|basic)[ \t]+)?(?:\[redacted\]|[^\s\[\]"'<>,;(){}&]+)`)

// sigv4Field matches the SigV4 Authorization components that carry the access
// ID and the signature.
var sigv4Field = regexp.MustCompile(`(?i)\b(Credential|Signature)=[^\s,;"]+`)

// keyQuery matches a key or token in a query string, under its usual names.
var keyQuery = regexp.MustCompile(`(?i)[?&](?:key|api_key|apikey|access_token|token)=[^\s&"']+`)

// providerKey matches credentials by the prefix their issuer gives them:
// Anthropic, Google, AWS access IDs and Bedrock bearer keys.
var providerKey = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{16,}|AIza[0-9A-Za-z_-]{35}|(?:AKIA|ASIA|ABSK)[A-Z0-9]{16})\b`)

// redactSecrets strips what must never leave the client from text an upstream
// sent back: the API key itself, wherever it appears, and any bearer, token or
// basic credential, even one the provider generated for another purpose. A
// provider that echoes the request in its error body would otherwise put the
// key into the transcript, the log and the terminal.
func redactSecrets(text, apiKey string) string {
	if text == "" {
		return text
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		text = strings.ReplaceAll(text, key, redactedMarker)
	}
	return credentialScheme.ReplaceAllString(text, "$1 "+redactedMarker)
}

// redactMany is redactSecrets for every secret an attempt resolved, with the
// credential-shaped fields a multi-provider route can reflect: provider key
// headers, SigV4 components, key query parameters and well-known key prefixes.
func redactMany(text string, secrets []string) string {
	if text == "" {
		return text
	}
	for _, s := range secrets {
		if s = strings.TrimSpace(s); s != "" {
			text = strings.ReplaceAll(text, s, redactedMarker)
		}
	}
	text = credentialScheme.ReplaceAllString(text, "$1 "+redactedMarker)
	text = sigv4Field.ReplaceAllString(text, "$1="+redactedMarker)
	text = credentialField.ReplaceAllStringFunc(text, func(m string) string {
		i := strings.IndexAny(m, ":=")
		return m[:i+1] + separatorSpace(m[i]) + redactedMarker
	})
	text = authorizationField.ReplaceAllStringFunc(text, func(m string) string {
		i := strings.IndexAny(m, ":=")
		if parts := authorizationField.FindStringSubmatch(m); parts[2] != "" {
			return m[:i+1] + separatorSpace(m[i]) + parts[2] + " " + redactedMarker
		}
		return m[:i+1] + separatorSpace(m[i]) + redactedMarker
	})
	text = keyQuery.ReplaceAllStringFunc(text, func(m string) string {
		i := strings.IndexByte(m, '=')
		return m[:i+1] + redactedMarker
	})
	return providerKey.ReplaceAllString(text, redactedMarker)
}

// separatorSpace restores the space a "Name: value" pair had and omits it
// for a "name=value" pair.
func separatorSpace(sep byte) string {
	if sep == ':' {
		return " "
	}
	return ""
}

// redactLiterals strips the resolved secrets only, leaving model prose that
// merely mentions a credential scheme intact.
func redactLiterals(text string, secrets []string) string {
	if text == "" {
		return text
	}
	for _, s := range secrets {
		if s = strings.TrimSpace(s); s != "" {
			text = strings.ReplaceAll(text, s, redactedMarker)
		}
	}
	return providerKey.ReplaceAllString(text, redactedMarker)
}

// containsSecret reports whether any resolved secret appears whole in text.
func containsSecret(text string, secrets []string) bool {
	for _, s := range secrets {
		if s = strings.TrimSpace(s); s != "" && strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// ansiSequence is an escape sequence (CSI with parameters, or a two-byte
// escape) removed as a unit before other control characters are dropped.
var ansiSequence = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|[@-Z\\-_])")

// safeLegacyMessage is the message kept from an error body that is not a
// provider error document: ANSI sequences and controls stripped, secrets
// redacted before the cut, at most 200 runes, and nothing at all when what
// remains looks like a URL, a credential or an opaque token rather than a
// sentence.
func safeLegacyMessage(body string, secrets []string) string {
	body = strings.TrimSpace(body)
	if body == "" || len(body) > 64*1024 {
		return ""
	}
	body = ansiSequence.ReplaceAllString(body, "")
	clean := make([]rune, 0, len(body))
	for _, r := range body {
		if r == '\n' || r == '\t' {
			clean = append(clean, ' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		clean = append(clean, r)
	}
	body = strings.Join(strings.Fields(string(clean)), " ")
	if body == "" || strings.ContainsAny(body, "{}[]<>") || strings.Contains(body, "://") || suspiciousToken(body) {
		return ""
	}
	body = redactMany(body, secrets)
	body, _ = CutRunes(body, 200)
	body = strings.TrimSpace(body)
	if strings.Contains(body, redactedMarker) {
		return ""
	}
	return body
}

// tokenLike matches a run that reads as an opaque value rather than a word: a
// long stretch without spaces carrying both letters and digits.
var tokenLike = regexp.MustCompile(`^[A-Za-z0-9_\-+/=.]*[A-Za-z0-9+/=]*[0-9][A-Za-z0-9_\-+/=.]*$`)

// suspiciousToken reports whether body is one opaque value, or contains a word
// long enough to be a key rather than prose.
func suspiciousToken(body string) bool {
	for _, word := range strings.Fields(body) {
		if len(word) >= 32 && tokenLike.MatchString(word) {
			return true
		}
	}
	return false
}

// CutRunes limits text by code points, not terminal columns or wire bytes.
func CutRunes(s string, n int) (string, bool) {
	for i := range s {
		if n <= 0 {
			return s[:i], true
		}
		n--
	}
	return s, false
}
