package agentkit

// Audiences of the kit: the same guides are read by a person's agent and by a TeknoirBot at each of
// its access levels, and a passage that fits one reader may be wrong or unwelcome for another. A
// passage meant for some of them only sits between a `<!-- for: ... -->` line and a
// `<!-- /for -->` line; Render drops it for every other reader and removes the tag lines themselves.
// Untagged text is for every audience, so a kit without tags renders byte for byte as it is.

import (
	"fmt"
	"regexp"
	"strings"
)

// View describes who reads the kit.
type View struct {
	Person bool   // a person's agent (tnctl agent install default)
	Level  string // bot only: "none" | "read" | "creator"
	Device bool   // bot only: device access is on (meaningful at creator)
	Host   bool   // bot only: root on its own computer is on
}

// The audience tokens a block's `for:` line may name.
const (
	audiencePerson   = "person"
	audienceBot      = "bot"
	audienceNone     = "none"
	audienceRead     = "read"
	audienceCreator  = "creator"
	audienceDevice   = "device"
	audienceNoDevice = "nodevice"
	audienceHost     = "host"
)

// audienceTokens are the tokens a block may name, for the error and the lint.
var audienceTokens = []string{
	audiencePerson, audienceBot, audienceNone, audienceRead, audienceCreator,
	audienceDevice, audienceNoDevice, audienceHost,
}

var (
	// forOpenRE matches a block's opening line: `<!-- for: <tokens> -->`, with or without spaces
	// around it on the line.
	forOpenRE = regexp.MustCompile(`^[ \t]*<!--[ \t]+for:[ \t]*(.*?)[ \t]*-->[ \t]*$`)
	// forCloseRE matches a block's closing line: `<!-- /for -->`.
	forCloseRE = regexp.MustCompile(`^[ \t]*<!--[ \t]+/for[ \t]*-->[ \t]*$`)
)

// audience is the set of tokens the view's reader answers to: a person's view is {person}; a bot's
// view is {bot, <level>}, plus device or nodevice at creator and host when root is on.
func (v View) audience() map[string]bool {
	if v.Person {
		return map[string]bool{audiencePerson: true}
	}
	set := map[string]bool{audienceBot: true}
	if v.Level != "" {
		set[v.Level] = true
	}
	if v.Level == audienceCreator {
		if v.Device {
			set[audienceDevice] = true
		} else {
			set[audienceNoDevice] = true
		}
	}
	if v.Host {
		set[audienceHost] = true
	}
	return set
}

// Render returns src with the blocks that do not fit the view removed, tag lines included. Every
// other byte, line endings included, is kept as it is: a source without tags renders to itself.
func Render(src []byte, v View) ([]byte, error) {
	return filterTags(src, v.audience())
}

// LintTags reports the first bad tag in src, with its 1-based line number: a close without an open,
// an open inside an open, an open never closed, an unknown or empty token list, or a tag inside the
// leading frontmatter (which never reaches a reader, so a tag there does nothing).
func LintTags(src []byte) error {
	_, err := filterTags(src, nil)
	return err
}

// line is one line of src: its text without the terminator, and the terminator itself.
type line struct {
	text string
	end  string
}

// splitLines cuts src into lines, keeping the "\n" and "\r\n" terminator of each and the text of a
// last line without one.
func splitLines(src []byte) []line {
	var out []line
	s := string(src)
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, line{text: s})
			break
		}
		text, end := s[:i], "\n"
		if strings.HasSuffix(text, "\r") {
			text, end = text[:len(text)-1], "\r\n"
		}
		out = append(out, line{text: text, end: end})
		s = s[i+1:]
	}
	return out
}

// frontmatterRange is the range of lines [begin, end] of the leading frontmatter, or 0, -1 if there
// is none: a first line of exactly "---" up to the next line of exactly "---". An unclosed block is
// not frontmatter, so its tags are read as ordinary text.
func frontmatterRange(lines []line) (begin, end int) {
	if len(lines) == 0 || strings.TrimSpace(lines[0].text) != "---" {
		return 0, -1
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i].text) == "---" {
			return 0, i
		}
	}
	return 0, -1
}

// filterTags walks src and returns the bytes to keep: with aud nil it only checks the tags and
// returns nothing, which is what LintTags does.
func filterTags(src []byte, aud map[string]bool) ([]byte, error) {
	lines := splitLines(src)
	fmBegin, fmEnd := frontmatterRange(lines)
	var out []byte
	open, keep, openLine := false, false, 0
	for i, ln := range lines {
		n := i + 1
		isOpen, isClose := forOpenRE.MatchString(ln.text), forCloseRE.MatchString(ln.text)
		if i >= fmBegin && i <= fmEnd && (isOpen || isClose) {
			return nil, fmt.Errorf("line %d: a for: tag in the frontmatter: tags belong in the body, below the closing ---", n)
		}
		switch {
		case open && isOpen:
			return nil, fmt.Errorf("line %d: a for: block opened inside the one at line %d: blocks do not nest", n, openLine)
		case open && isClose:
			open = false
			continue
		case !open && isClose:
			return nil, fmt.Errorf("line %d: <!-- /for --> without an opening <!-- for: ... -->", n)
		case !open && isOpen:
			tokens, err := parseTokens(forOpenRE.FindStringSubmatch(ln.text)[1], n)
			if err != nil {
				return nil, err
			}
			open, openLine = true, n
			keep = false
			for _, tok := range tokens {
				if aud[tok] {
					keep = true
				}
			}
			continue
		}
		if !open || keep {
			out = append(out, ln.text...)
			out = append(out, ln.end...)
		}
	}
	if open {
		return nil, fmt.Errorf("line %d: the <!-- for: ... --> block is never closed: add a <!-- /for --> line", openLine)
	}
	return out, nil
}

// parseTokens reads the tokens of an opening tag: a comma-separated list of names from
// audienceTokens, whose spaces around a comma are allowed.
func parseTokens(s string, n int) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("line %d: empty token list: name who the block is for, e.g. <!-- for: person -->", n)
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return nil, fmt.Errorf("line %d: empty token in %q", n, s)
		}
		if !validToken(tok) {
			return nil, fmt.Errorf("line %d: unknown audience %q: use one of %s", n, tok, strings.Join(audienceTokens, ", "))
		}
		out = append(out, tok)
	}
	return out, nil
}

// validToken reports whether tok names an audience.
func validToken(tok string) bool {
	for _, t := range audienceTokens {
		if t == tok {
			return true
		}
	}
	return false
}

// audienceView maps an install audience to the view of the kit it installs in, and false for raw,
// which installs the kit's bytes as they are. Host is off for every install audience: a bot's own
// computer is known when it reads the kit, not when its image installs it.
func audienceView(a string) (View, bool, error) {
	switch strings.TrimSpace(a) {
	case "", "person":
		return View{Person: true}, true, nil
	case "bot-none":
		return View{Level: audienceNone}, true, nil
	case "bot-read":
		return View{Level: audienceRead}, true, nil
	case "bot-creator":
		return View{Level: audienceCreator}, true, nil
	case "bot-creator-device":
		return View{Level: audienceCreator, Device: true}, true, nil
	case "raw":
		return View{}, false, nil
	}
	return View{}, false, fmt.Errorf("unknown audience %q: use person, bot-none, bot-read, bot-creator, bot-creator-device or raw", a)
}
