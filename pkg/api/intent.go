package api

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// MaxIntentBytes is the most of a command line the x-teknoir-intent header carries.
const MaxIntentBytes = 1000

// secretKeyPattern matches a flag name or a key=value key whose value is a secret: the value is kept
// out of the intent the hub shows a person as "the bot says: …".
var secretKeyPattern = regexp.MustCompile(`(?i)pass|secret|token|key|cred`)

// pairFlag reports whether name is a flag whose value is one key=value pair (--set k=v, -s k=v).
func pairFlag(name string) bool {
	return name == "set" || name == "s"
}

// Intent is the command line `tnctl <args…>` that a bot sends with a write, as the person's approval
// card shows it. An argument is quoted only when it holds a blank or a quote. The value of a flag or
// of a key=value pair whose name looks like a secret becomes ***, so a password or a token never
// reaches the hub's card. Control characters are dropped and the line is cut to MaxIntentBytes on a
// rune boundary.
func Intent(args []string) string {
	words := make([]string, 0, len(args)+1)
	words = append(words, "tnctl")
	// next says what the following argument is: a secret value, one key=value pair, or nothing
	// special.
	const (
		nextPlain = iota
		nextSecret
		nextPair
	)
	next := nextPlain
	for _, raw := range args {
		a := stripControl(raw)
		if next != nextPlain {
			switch next {
			case nextSecret:
				a = "***"
			case nextPair:
				a = redactPair(a)
			}
			next = nextPlain
			words = append(words, quoteArg(a))
			continue
		}
		if name, value, hasValue, isFlag := splitFlag(a); isFlag {
			switch {
			case secretKeyPattern.MatchString(name):
				if hasValue {
					a = a[:len(a)-len(value)] + "***"
				} else {
					next = nextSecret
				}
			case pairFlag(name) && hasValue:
				a = a[:len(a)-len(value)] + redactPair(value)
			case pairFlag(name):
				next = nextPair
			}
			words = append(words, quoteArg(a))
			continue
		}
		words = append(words, quoteArg(redactPair(a)))
	}
	return cutBytesRunes(strings.Join(words, " "), MaxIntentBytes)
}

// splitFlag reports whether a is a flag argument (--name, --name=value, -n or -n=value) and returns
// the name without its dashes and, when written as --name=value, the value after the first "=".
func splitFlag(a string) (name, value string, hasValue, ok bool) {
	if len(a) < 2 || a[0] != '-' || a == "--" {
		return "", "", false, false
	}
	body := strings.TrimLeft(a, "-")
	if body == "" {
		return "", "", false, false
	}
	name = body
	if i := strings.IndexByte(body, '='); i >= 0 {
		name, value, hasValue = body[:i], body[i+1:], true
	}
	return name, value, hasValue, true
}

// redactPair replaces the value of a key=value argument whose key looks like a secret with ***, and
// leaves anything else as it is.
func redactPair(a string) string {
	i := strings.IndexByte(a, '=')
	if i <= 0 {
		return a
	}
	if !secretKeyPattern.MatchString(a[:i]) {
		return a
	}
	return a[:i+1] + "***"
}

// stripControl drops every control character (also newline and tab) from s: the intent is one line
// of one header.
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// quoteArg quotes an argument only when it holds a blank or a quote, and escapes what is inside it.
func quoteArg(s string) string {
	if strings.ContainsAny(s, " \t\"'") {
		return strconv.Quote(s)
	}
	return s
}

// cutBytesRunes cuts s to at most n bytes without splitting a UTF-8 sequence.
func cutBytesRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

// utf8Start reports whether b can be the first byte of a UTF-8 sequence.
func utf8Start(b byte) bool {
	return b&0xC0 != 0x80
}
