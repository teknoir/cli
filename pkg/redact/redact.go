// Package redact masks credentials and tokens before text reaches logs, events, or model contexts.
package redact

import "regexp"

const replacement = "[REDACTED]"

type rule struct {
	re   *regexp.Regexp
	repl string
}

// rules are applied in order: multi-line PEM blocks first, then structured bearer/token patterns.
var rules = []rule{
	{
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl: replacement,
	},
	{
		// Teknoir keys and tokens: bot keys (tbk1.), approval replay tokens (tbx_),
		// relay task tokens (tbt_), and device grants (tbg_).
		re:   regexp.MustCompile(`\b(?:tbk1\.[A-Za-z0-9._-]{6,}|tb[xtg]_[A-Za-z0-9._-]{6,})`),
		repl: replacement,
	},
	{
		// Anthropic API keys.
		re:   regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{12,}`),
		repl: replacement,
	},
	{
		// GitHub personal access / fine-grained / app tokens.
		re:   regexp.MustCompile(`\b(?:(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
		repl: replacement,
	},
	{
		// AWS access key IDs.
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		repl: replacement,
	},
	{
		// JWTs (three base64url segments starting with {"...").
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
		repl: replacement,
	},
	{
		// Authorization Bearer headers or inline bearer tokens.
		re:   regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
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
