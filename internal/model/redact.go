package model

import (
	"regexp"
	"strings"
)

// redactedMarker stands in for a credential stripped from upstream text.
const redactedMarker = "[redacted]"

// credentialScheme matches a credential named by its scheme: whatever follows
// Bearer, Token or Basic up to the next separator, whatever its length or shape.
var credentialScheme = regexp.MustCompile(`(?i)\b(bearer|token|basic)[ \t]+[^\s\[\]"'<>,;(){}]+`)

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
