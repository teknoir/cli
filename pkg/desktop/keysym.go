package desktop

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Common X11 keysyms used by computer_toolset_20260801 (`key`, `hold_key`, modifier combos).
const (
	xkBackSpace = 0xff08
	xkTab       = 0xff09
	xkReturn    = 0xff0d
	xkPause     = 0xff13
	xkEscape    = 0xff1b
	xkHome      = 0xff50
	xkLeft      = 0xff51
	xkUp        = 0xff52
	xkRight     = 0xff53
	xkDown      = 0xff54
	xkPageUp    = 0xff55
	xkPageDown  = 0xff56
	xkEnd       = 0xff57
	xkPrint     = 0xff61
	xkInsert    = 0xff63
	xkMenu      = 0xff67
	xkDelete    = 0xffff

	xkF1  = 0xffbe
	xkF2  = 0xffbf
	xkF3  = 0xffc0
	xkF4  = 0xffc1
	xkF5  = 0xffc2
	xkF6  = 0xffc3
	xkF7  = 0xffc4
	xkF8  = 0xffc5
	xkF9  = 0xffc6
	xkF10 = 0xffc7
	xkF11 = 0xffc8
	xkF12 = 0xffc9

	xkShiftL   = 0xffe1
	xkShiftR   = 0xffe2
	xkControlL = 0xffe3
	xkControlR = 0xffe4
	xkCapsLock = 0xffe5
	xkMetaL    = 0xffe7
	xkAltL     = 0xffe9
	xkAltR     = 0xffea
	xkSuperL   = 0xffeb
	xkSuperR   = 0xffec

	xkSpace = 0x0020
)

var namedKeysyms = map[string]uint32{
	"backspace":    xkBackSpace,
	"bs":           xkBackSpace,
	"tab":          xkTab,
	"iso_left_tab": 0xfe20,
	"return":       xkReturn,
	"enter":        xkReturn,
	"kp_enter":     0xff8d,
	"pause":        xkPause,
	"escape":       xkEscape,
	"esc":          xkEscape,
	"space":        xkSpace,
	"home":         xkHome,
	"left":         xkLeft,
	"up":           xkUp,
	"right":        xkRight,
	"down":         xkDown,
	"page_up":      xkPageUp,
	"pageup":       xkPageUp,
	"prior":        xkPageUp,
	"page_down":    xkPageDown,
	"pagedown":     xkPageDown,
	"next":         xkPageDown,
	"end":          xkEnd,
	"print":        xkPrint,
	"insert":       xkInsert,
	"menu":         xkMenu,
	"delete":       xkDelete,
	"del":          xkDelete,
	"f1":           xkF1,
	"f2":           xkF2,
	"f3":           xkF3,
	"f4":           xkF4,
	"f5":           xkF5,
	"f6":           xkF6,
	"f7":           xkF7,
	"f8":           xkF8,
	"f9":           xkF9,
	"f10":          xkF10,
	"f11":          xkF11,
	"f12":          xkF12,
	"shift":        xkShiftL,
	"shift_l":      xkShiftL,
	"shift_r":      xkShiftR,
	"ctrl":         xkControlL,
	"control":      xkControlL,
	"control_l":    xkControlL,
	"control_r":    xkControlR,
	"caps_lock":    xkCapsLock,
	"capslock":     xkCapsLock,
	"alt":          xkAltL,
	"alt_l":        xkAltL,
	"alt_r":        xkAltR,
	"meta":         xkMetaL,
	"meta_l":       xkMetaL,
	"super":        xkSuperL,
	"super_l":      xkSuperL,
	"super_r":      xkSuperR,
	"cmd":          xkSuperL,
	"command":      xkSuperL,
	"win":          xkSuperL,
	"plus":         '+',
	"minus":        '-',
	"equal":        '=',
	"underscore":   '_',
	"slash":        '/',
	"backslash":    '\\',
	"period":       '.',
	"comma":        ',',
	"semicolon":    ';',
	"colon":        ':',
	"apostrophe":   '\'',
	"quotedbl":     '"',
	"grave":        '`',
	"asciitilde":   '~',
	"bracketleft":  '[',
	"bracketright": ']',
	"braceleft":    '{',
	"braceright":   '}',
	"parenleft":    '(',
	"parenright":   ')',
	"exclam":       '!',
	"at":           '@',
	"numbersign":   '#',
	"dollar":       '$',
	"percent":      '%',
	"asciicircum":  '^',
	"ampersand":    '&',
	"asterisk":     '*',
	"less":         '<',
	"greater":      '>',
	"question":     '?',
	"bar":          '|',
}

// ParseKeyCombo parses an xdotool/Anthropic key combo like "ctrl+shift+t", "Return",
// "Alt+F4", or "ctrl++" into an ordered slice of X11 keysyms (modifiers first, key last).
func ParseKeyCombo(combo string) ([]uint32, error) {
	s := strings.TrimSpace(combo)
	if s == "" {
		return nil, fmt.Errorf("empty key specification")
	}
	parts := splitCombo(s)
	out := make([]uint32, 0, len(parts))
	for _, p := range parts {
		sym, err := LookupKeysym(p)
		if err != nil {
			return nil, err
		}
		out = append(out, sym)
	}
	return out, nil
}

// splitCombo splits "ctrl+shift+t" on '+', preserving a literal trailing '+' ("ctrl++" -> ["ctrl", "+"]).
func splitCombo(s string) []string {
	if s == "+" {
		return []string{"+"}
	}
	var parts []string
	for len(s) > 0 {
		idx := strings.IndexByte(s, '+')
		if idx < 0 {
			parts = append(parts, s)
			break
		}
		if idx == 0 {
			// Literal '+' token (e.g. second '+' in "ctrl++").
			parts = append(parts, "+")
			s = s[1:]
			continue
		}
		parts = append(parts, s[:idx])
		s = s[idx+1:]
		if s == "+" {
			parts = append(parts, "+")
			break
		}
	}
	return parts
}

// LookupKeysym resolves a single key name or single Unicode character to its X11 keysym.
func LookupKeysym(token string) (uint32, error) {
	t := strings.TrimSpace(token)
	if t == "" {
		return 0, fmt.Errorf("empty key token")
	}
	if sym, ok := namedKeysyms[strings.ToLower(t)]; ok {
		return sym, nil
	}
	r, sz := utf8.DecodeRuneInString(t)
	if sz == len(t) && r != utf8.RuneError {
		return RuneToKeysym(r), nil
	}
	return 0, fmt.Errorf("unknown key %q", token)
}

// RuneToKeysym converts a Unicode rune to its X11 keysym.
func RuneToKeysym(r rune) uint32 {
	switch r {
	case '\n', '\r':
		return xkReturn
	case '\t':
		return xkTab
	case '\b':
		return xkBackSpace
	}
	if r >= 0x20 && r <= 0x7e {
		return uint32(r)
	}
	if r >= 0xa0 && r <= 0xff {
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}
