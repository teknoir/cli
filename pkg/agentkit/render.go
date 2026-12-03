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
	Device bool   // bot only: this reader runs device commands (meaningful at creator)
	Host   bool   // bot only: root on its own computer is on
	// LeadDevice: the platform gives this bot device access and the bot itself is at Act as me, but
	// this reader runs no device command (its own level or tools are below the one that does). The
	// lead, another member that may act, or the person runs them; "Act as me" is no answer.
	LeadDevice bool
	// NoDevice: the platform gives this bot no device access. The words "not enabled on this
	// platform" are right for every reader that would otherwise run a device command.
	NoDevice bool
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
	audienceLead     = "devicelead"
	audienceBotRead  = "botread"
	audienceHost     = "host"
)

// audienceTokens are the tokens a block may name, for the error and the lint.
var audienceTokens = []string{
	audiencePerson, audienceBot, audienceNone, audienceRead, audienceCreator,
	audienceDevice, audienceNoDevice, audienceLead, audienceBotRead, audienceHost,
}

var (
	// forOpenRE matches a block's opening line: `<!-- for: <tokens> -->`, with or without spaces
	// around it on the line.
	forOpenRE = regexp.MustCompile(`^[ \t]*<!--[ \t]+for:[ \t]*(.*?)[ \t]*-->[ \t]*$`)
	// forCloseRE matches a block's closing line: `<!-- /for -->`.
	forCloseRE = regexp.MustCompile(`^[ \t]*<!--[ \t]+/for[ \t]*-->[ \t]*$`)
	// forMalformedRE matches a line that looks like an attempt at a for: tag without being one, so
	// it is reported rather than left in the text as an invisible comment.
	forMalformedRE = regexp.MustCompile(`^[ \t]*<!--\s*/?\s*for\b`)
)

// audience is the set of tokens the view's reader answers to: a person's view is {person}; a bot's
// view is {bot, <level>} plus, at creator, device or nodevice, and at read one of botread (the bot
// itself is at read, so Act as me is the way to hands), devicelead (the bot has device access but
// this reader runs no device command) or nodevice; host when root is on.
func (v View) audience() map[string]bool {
	if v.Person {
		return map[string]bool{audiencePerson: true}
	}
	set := map[string]bool{audienceBot: true}
	if v.Level != "" {
		set[v.Level] = true
	}
	switch v.Level {
	case audienceCreator:
		switch {
		case v.Device:
			set[audienceDevice] = true
		case v.LeadDevice:
			set[audienceLead] = true
		default:
			set[audienceNoDevice] = true
		}
	case audienceRead:
		switch {
		case v.LeadDevice:
			set[audienceLead] = true
		case v.NoDevice:
			set[audienceNoDevice] = true
		default:
			set[audienceBotRead] = true
		}
	}
	if v.Host {
		set[audienceHost] = true
	}
	return set
}

// Render returns src with the blocks that do not fit the view removed, tag lines included. Every
// other byte, line endings included, is kept as it is: a source without tags renders to itself.
// src is a whole file, so a leading frontmatter is recognised and a tag in it is an error.
func Render(src []byte, v View) ([]byte, error) {
	return filterTags(src, v.audience(), true)
}

// RenderBody is Render for a guide's body: the text already cut from its file, so a leading "---"
// line is a markdown divider and not frontmatter, and a tag below it is body text.
func RenderBody(src []byte, v View) ([]byte, error) {
	return filterTags(src, v.audience(), false)
}

// LintTags reports the first bad tag in src, with its 1-based line number: a close without an open,
// an open inside an open, an open never closed, an unknown or empty token list, a malformed tag, or
// a tag inside the leading frontmatter (which never reaches a reader, so a tag there does nothing).
func LintTags(src []byte) error {
	_, err := filterTags(src, nil, true)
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
// is none: a first line of exactly "---" up to the next line of exactly "---". A leading UTF-8 BOM is
// ignored, as splitSkill ignores it. An unclosed block is not frontmatter, so its tags are read as
// ordinary text.
func frontmatterRange(lines []line) (begin, end int) {
	if len(lines) == 0 || strings.TrimSpace(strings.TrimPrefix(lines[0].text, "\ufeff")) != "---" {
		return 0, -1
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i].text) == "---" {
			return 0, i
		}
	}
	return 0, -1
}

// fence is an open fenced code block: the fence character and the length of its opening run, so a
// closing fence of the same character and at least that length ends it.
type fence struct {
	ch  byte
	run int
}

// fenceOf reads a line that opens or closes a fenced code block: after optional spaces, a run of
// three or more "`" or "~".
func fenceOf(text string) (fence, bool) {
	s := strings.TrimLeft(text, " \t")
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return fence{}, false
	}
	ch := s[0]
	i := 0
	for i < len(s) && s[i] == ch {
		i++
	}
	if i < 3 {
		return fence{}, false
	}
	return fence{ch: ch, run: i}, true
}

// fenceIn reports whether text is a fence that ends the open one: the same character, and at least
// the opening run's length, after optional spaces.
func (f fence) ends(text string) bool {
	got, ok := fenceOf(text)
	return ok && got.ch == f.ch && got.run >= f.run
}

// filterTags walks src and returns the bytes to keep: with aud nil it only checks the tags and
// returns nothing, which is what LintTags does. With detectFrontmatter false src is a guide's body,
// already cut from its file, so a leading "---" is a divider and not frontmatter. A tag line inside a
// fenced code block is ordinary text: it is neither matched nor removed, and it keeps its fence.
func filterTags(src []byte, aud map[string]bool, detectFrontmatter bool) ([]byte, error) {
	lines := splitLines(src)
	fmBegin, fmEnd := 0, -1
	if detectFrontmatter {
		fmBegin, fmEnd = frontmatterRange(lines)
	}
	var out []byte
	open, keep, openLine := false, false, 0
	var fencing *fence
	for i, ln := range lines {
		n := i + 1
		if fencing != nil {
			if fencing.ends(ln.text) {
				fencing = nil
			}
		} else if f, ok := fenceOf(ln.text); ok {
			fencing = &f
		}
		// The tags are matched only outside a fence: a tag line there is documentation of the tag,
		// and a fence that a dropped block drops is dropped with it.
		isOpen, isClose := false, false
		if fencing == nil {
			isOpen, isClose = forOpenRE.MatchString(ln.text), forCloseRE.MatchString(ln.text)
		}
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
		case !isOpen && !isClose && fencing == nil && forMalformedRE.MatchString(ln.text):
			return nil, fmt.Errorf("line %d: malformed for: tag (write <!-- for: tokens --> or <!-- /for -->)", n)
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
