// Package redact masks credentials and tokens before text reaches logs, events, or model contexts.
package redact

import "regexp"

const replacement = "[REDACTED]"

type rule struct {
	re   *regexp.Regexp
	repl string
}

// rules are applied in order: multi-line (including truncated) PEM blocks first,
// then distinctive prefixed tokens, AWS secrets, JWTs, and Bearer/Basic auth headers.
var rules = []rule{
	{
		// Full or truncated PEM private key block (output caps may cut off the END footer).
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:.*?-----END [A-Z0-9 ]*PRIVATE KEY-----|.*$)`),
		repl: replacement,
	},
	{
		// Teknoir keys and tokens: bot keys (tbk1.), approval replay tokens (tbx_),
		// relay task tokens (tbt_), and device grants (tbg_). No leading \b so URL-encoded
		// or prefixed forms like %22tbk1.... or KEY_tbt_... are still masked.
		re:   regexp.MustCompile(`(?:tbk1\.[A-Za-z0-9._-]{6,}|tb[xtg]_[A-Za-z0-9._-]{6,})`),
		repl: replacement,
	},
	{
		// Anthropic API keys.
		re:   regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{12,}`),
		repl: replacement,
	},
	{
		// GitHub personal access / fine-grained / app tokens.
		re:   regexp.MustCompile(`(?:(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
		repl: replacement,
	},
	{
		// AWS access key IDs.
		re:   regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		repl: replacement,
	},
	{
		// AWS secret access key assignments (env/ini/json).
		re:   regexp.MustCompile(`(?i)(aws_secret_access_key["']?\s*[:=]\s*["']?)[A-Za-z0-9/+=]{32,48}`),
		repl: "${1}" + replacement,
	},
	{
		// JWTs (three base64url segments starting with {"...").
		re:   regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`),
		repl: replacement,
	},
	{
		// Explicit Authorization headers (HTTP, JSON, YAML, or quoted forms) redact any token
		// value (including quoted token values) without swallowing surrounding quotes or punctuation.
		re:   regexp.MustCompile(`(?i)(["']?Authorization["']?\s*:\s*["']?(?:Bearer|Basic)\s+["']?)(?:\[REDACTED\]|[^\s"',;}\]]+)`),
		repl: "${1}" + replacement,
	},
	{
		// Bare "Bearer <token>" outside an Authorization header. Require either >=20 token chars
		// or >=8 token chars containing a digit or non-letter token character anywhere so ordinary
		// prose like "bearer authentication" is not redacted.
		re:   regexp.MustCompile(`(?i)\b(Bearer\s+)(?:[A-Za-z0-9._~+/=-]{20,}|(?:[A-Za-z0-9._~+/=-]{7,}[0-9._~+/=-][A-Za-z0-9._~+/=-]*|[A-Za-z0-9._~+/=-]*[0-9._~+/=-][A-Za-z0-9._~+/=-]{7,}))`),
		repl: "${1}" + replacement,
	},
	{
		// Bare "Basic <base64>" outside an Authorization header. Matches padded base64,
		// base64 containing digits/'+', uppercase-only >=20 base64, or mixed-case base64
		// (like "dXNlcjpwYXNz") while leaving ordinary lowercase or TitleCase prose
		// (e.g. "basic authentication/authorization") untouched.
		re:   regexp.MustCompile(`\b([Bb][Aa][Ss][Ii][Cc]\s+)(?:[A-Z0-9+/]{20,}={0,2}|[A-Za-z0-9+/]{8,}={1,2}|[A-Za-z0-9+/]{7,}[0-9+][A-Za-z0-9+/=]*|[A-Za-z0-9+/]*[0-9+][A-Za-z0-9+/=]{7,}|[a-z][A-Za-z0-9+/]*[A-Z][A-Za-z0-9+/]{6,}|[A-Z][A-Za-z0-9+/]*[a-z][A-Za-z0-9+/]*[A-Z][A-Za-z0-9+/]{4,})`),
		repl: "${1}" + replacement,
	},
}

// Text returns s with known credential shapes replaced by [REDACTED].
func Text(s string) string {
	for _, r := range rules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return s
}

// Bytes returns a redacted copy of b.
func Bytes(b []byte) []byte {
	return []byte(Text(string(b)))
}
