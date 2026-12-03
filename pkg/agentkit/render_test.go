package agentkit

import (
	"strings"
	"testing"
)

// views are the readers the tag tests render for: a person's agent, and a TeknoirBot at each level,
// with and without device access and with root on its own computer.
var renderViews = map[string]View{
	"person":             {Person: true},
	"bot none":           {Level: "none"},
	"bot read":           {Level: "read"},
	"bot read no device": {Level: "read", NoDevice: true},
	"bot read with lead": {Level: "read", LeadDevice: true},
	"bot creator":        {Level: "creator"},
	"bot creator device": {Level: "creator", Device: true},
	"bot creator lead":   {Level: "creator", LeadDevice: true},
	"bot creator host":   {Level: "creator", Host: true},
	"bot read host":      {Level: "read", Host: true},
	"bot none with host": {Level: "none", Host: true},
	"bot (no level)":     {Level: ""},
}

// TestRenderUntagged: a file without tags renders byte for byte as it is, line endings included.
func TestRenderUntagged(t *testing.T) {
	srcs := []string{
		"",
		"# A guide\n\nSome text.\n",
		"no final newline",
		"---\nname: x\n---\nbody\n",
		"a\r\nb\r\n\r\nc\r\n",
	}
	for _, src := range srcs {
		for name, v := range renderViews {
			got, err := Render([]byte(src), v)
			if err != nil {
				t.Errorf("%q for the %s view: %v", src, name, err)
				continue
			}
			if string(got) != src {
				t.Errorf("%q for the %s view = %q", src, name, got)
			}
		}
	}
}

// TestRenderTokens: each token is kept exactly for the views whose audience it names.
func TestRenderTokens(t *testing.T) {
	tokens := []string{"person", "bot", "none", "read", "creator", "device", "nodevice", "devicelead", "botread", "host"}
	want := map[string][]string{
		"person":             {"person"},
		"bot none":           {"bot", "none"},
		"bot read":           {"bot", "read", "botread"},
		"bot read no device": {"bot", "read", "nodevice"},
		"bot read with lead": {"bot", "read", "devicelead"},
		"bot creator":        {"bot", "creator", "nodevice"},
		"bot creator device": {"bot", "creator", "device"},
		"bot creator lead":   {"bot", "creator", "devicelead"},
		"bot creator host":   {"bot", "creator", "nodevice", "host"},
		"bot read host":      {"bot", "read", "botread", "host"},
		"bot none with host": {"bot", "none", "host"},
		"bot (no level)":     {"bot"},
	}
	for viewName, kept := range want {
		v := renderViews[viewName]
		for _, tok := range tokens {
			src := "before\n<!-- for: " + tok + " -->\ninside\n<!-- /for -->\nafter\n"
			got, err := Render([]byte(src), v)
			if err != nil {
				t.Fatalf("%s/%s: %v", viewName, tok, err)
			}
			isKept := false
			for _, k := range kept {
				if k == tok {
					isKept = true
				}
			}
			want := "before\nafter\n"
			if isKept {
				want = "before\ninside\nafter\n"
			}
			if string(got) != want {
				t.Errorf("the %s view with the %q block = %q, want %q", viewName, tok, got, want)
			}
		}
	}
}

// TestRenderMultipleTokens: a block with several tokens is kept when any of them fits.
func TestRenderMultipleTokens(t *testing.T) {
	src := "<!-- for: read, creator -->\nboth\n<!-- /for -->\n"
	for name, v := range map[string]struct {
		view View
		keep bool
	}{
		"person":             {View{Person: true}, false},
		"bot none":           {View{Level: "none"}, false},
		"bot read":           {View{Level: "read"}, true},
		"bot creator":        {View{Level: "creator"}, true},
		"bot creator device": {View{Level: "creator", Device: true}, true},
	} {
		got, err := Render([]byte(src), v.view)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := ""
		if v.keep {
			want = "both\n"
		}
		if string(got) != want {
			t.Errorf("the %s view = %q, want %q", name, got, want)
		}
	}
}

// TestRenderNoDevice: nodevice is a creator without device access only, and device a creator with it.
func TestRenderNoDevice(t *testing.T) {
	src := "<!-- for: device -->\ndev\n<!-- /for -->\n<!-- for: nodevice -->\nnodev\n<!-- /for -->\n"
	cases := []struct {
		name string
		v    View
		want string
	}{
		{"creator without device", View{Level: "creator"}, "nodev\n"},
		{"creator with device", View{Level: "creator", Device: true}, "dev\n"},
		{"creator below the bot's level", View{Level: "creator", LeadDevice: true}, ""},
		{"read on a read bot", View{Level: "read"}, ""},
		{"read on a bot without device access", View{Level: "read", NoDevice: true}, "nodev\n"},
		{"read with the device flag set", View{Level: "read", Device: true}, ""},
		{"person", View{Person: true}, ""},
	}
	for _, tc := range cases {
		got, err := Render([]byte(src), tc.v)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if string(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRenderTagLines: the tag lines go and the lines around them stay, at any indentation, with the
// line endings of the file.
func TestRenderTagLines(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"spaces in the tag", "a\n  <!--  for:  person  -->  \nb\n <!-- /for --> \nc\n", "a\nb\nc\n"},
		{"tabs in the tag", "a\n\t<!--\tfor:\tbot\t-->\t\nb\n\t<!--\t/for\t-->\t\nc\n", "a\nc\n"},
		{"CRLF keeps its endings", "a\r\n<!-- for: bot -->\r\nb\r\n<!-- /for -->\r\nc\r\n", "a\r\nc\r\n"},
		{"a blank line after the close stays", "<!-- for: person -->\nb\n<!-- /for -->\n\nx\n", "b\n\nx\n"},
		{"a block at the very start and end", "<!-- for: person -->\nb\n<!-- /for -->\n", "b\n"},
		{"a kept block by itself", "<!-- for: person -->\nb\n<!-- /for -->", "b\n"},
	}
	for _, tc := range cases {
		got, err := Render([]byte(tc.src), View{Person: true})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if string(got) != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRenderErrors: every bad tag is refused with its 1-based line.
func TestRenderErrors(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"close without open", "a\n<!-- /for -->\n", "line 2: <!-- /for --> without an opening"},
		{"open inside open", "<!-- for: bot -->\na\n<!-- for: person -->\n", "line 3: a for: block opened inside the one at line 1"},
		{"open never closed", "a\n\n<!-- for: bot -->\nb\n", "line 3: the <!-- for: ... --> block is never closed"},
		{"unknown token", "<!-- for: person, human -->\n", `line 1: unknown audience "human"`},
		{"empty token list", "<!-- for: -->\n", "line 1: empty token list"},
		{"empty token in a list", "<!-- for: person, -->\n", `line 1: empty token in "person,"`},
		{"tag in frontmatter", "---\nname: x\n<!-- for: bot -->\n---\nbody\n", "line 3: a for: tag in the frontmatter"},
	}
	for _, tc := range cases {
		_, err := Render([]byte(tc.src), View{Person: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestLintTags: the lint reports the same errors without rendering, and passes a good file.
func TestLintTags(t *testing.T) {
	good := "---\nname: x\n---\n<!-- for: person, bot -->\ntext\n<!-- /for -->\n"
	if err := LintTags([]byte(good)); err != nil {
		t.Errorf("LintTags on a good file: %v", err)
	}
	for _, src := range []string{
		"<!-- /for -->\n",
		"<!-- for: bot -->\n<!-- for: person -->\n<!-- /for -->\n<!-- /for -->\n",
		"<!-- for: bot -->\n",
		"<!-- for: nobody -->\n<!-- /for -->\n",
		"---\n<!-- /for -->\n---\n",
	} {
		if err := LintTags([]byte(src)); err == nil {
			t.Errorf("LintTags(%q) found no problem", src)
		}
	}
	// The frontmatter's own tag is an error too, which a filter that never renders would miss.
	if err := LintTags([]byte("---\n<!-- for: person -->\n---\n")); err == nil ||
		!strings.Contains(err.Error(), "frontmatter") {
		t.Errorf("a tag in the frontmatter: %v", err)
	}
}

// TestRenderFrontmatterNotClosed: a leading "---" that is never closed is not frontmatter, so tags
// below it are ordinary text.
func TestRenderFrontmatterNotClosed(t *testing.T) {
	src := "---\n<!-- for: person -->\ntext\n<!-- /for -->\n"
	got, err := Render([]byte(src), View{Person: true})
	if err != nil {
		t.Fatalf("%v", err)
	}
	if string(got) != "---\ntext\n" {
		t.Errorf("got %q", got)
	}
}

// TestRenderBodyNoFrontmatter: RenderBody reads a guide's body, already cut from its file, so a
// leading "---" is a markdown divider and a tag below it is body text. Render, on the whole file,
// still reports the same text as a tag in the frontmatter.
func TestRenderBodyNoFrontmatter(t *testing.T) {
	src := "---\nintro\n<!-- for: person -->\nx\n<!-- /for -->\n---\nrest\n"
	got, err := RenderBody([]byte(src), View{Person: true})
	if err != nil {
		t.Fatalf("RenderBody: %v", err)
	}
	if want := "---\nintro\nx\n---\nrest\n"; string(got) != want {
		t.Errorf("RenderBody = %q, want %q", got, want)
	}
	if _, err := Render([]byte(src), View{Person: true}); err == nil ||
		!strings.Contains(err.Error(), "frontmatter") {
		t.Errorf("Render on the whole file: %v, want the frontmatter error", err)
	}
}

// TestRenderFencedCode: a tag line inside a fenced code block is ordinary text: never matched,
// never removed and never an error, outside or inside a kept or dropped block.
func TestRenderFencedCode(t *testing.T) {
	t.Run("a fence outside the tags renders unchanged", func(t *testing.T) {
		src := "text\n```\n<!-- for: person -->\nexample\n<!-- /for -->\n```\n"
		got, err := Render([]byte(src), View{Level: "none"})
		if err != nil {
			t.Fatalf("%v", err)
		}
		if string(got) != src {
			t.Errorf("a bot view = %q, want the fenced example unchanged", got)
		}
	})
	t.Run("a lone tag in a fence lints clean", func(t *testing.T) {
		if err := LintTags([]byte("text\n~~~\n<!-- for: bot -->\n~~~\n")); err != nil {
			t.Errorf("a tag inside a fence: %v", err)
		}
	})
	t.Run("a fence inside a kept block is kept", func(t *testing.T) {
		src := "<!-- for: person -->\n```go\n<!-- for: bot -->\n<!-- /for -->\n```\n<!-- /for -->\n"
		got, err := Render([]byte(src), View{Person: true})
		if err != nil {
			t.Fatalf("%v", err)
		}
		if want := "```go\n<!-- for: bot -->\n<!-- /for -->\n```\n"; string(got) != want {
			t.Errorf("= %q, want the whole fence %q", got, want)
		}
	})
	t.Run("a fence inside a dropped block goes with it", func(t *testing.T) {
		src := "keep\n<!-- for: person -->\n```go\n<!-- for: bot -->\n<!-- /for -->\n```\n<!-- /for -->\nafter\n"
		got, err := Render([]byte(src), View{Level: "none"})
		if err != nil {
			t.Fatalf("%v", err)
		}
		if want := "keep\nafter\n"; string(got) != want {
			t.Errorf("= %q, want %q", got, want)
		}
	})
	t.Run("a longer closing fence ends it", func(t *testing.T) {
		src := "````\n<!-- for: person -->\n```\n<!-- /for -->\n````\n"
		got, err := Render([]byte(src), View{Level: "none"})
		if err != nil {
			t.Fatalf("%v", err)
		}
		if string(got) != src {
			t.Errorf("= %q, want the four-backtick fence unchanged", got)
		}
	})
}

// TestLintTagsBOM: a UTF-8 BOM before the frontmatter's "---" is ignored, as splitSkill ignores it,
// so a tag inside the frontmatter is still reported.
func TestLintTagsBOM(t *testing.T) {
	src := "\ufeff---\n<!-- for: person -->\nx\n<!-- /for -->\n---\n"
	err := LintTags([]byte(src))
	if err == nil || !strings.Contains(err.Error(), "frontmatter") {
		t.Errorf("LintTags with a BOM = %v, want the frontmatter error", err)
	}
}

// TestRenderMalformedTags: a line that tries to be a for: tag without being one is reported with
// its line, and never silently kept.
func TestRenderMalformedTags(t *testing.T) {
	cases := map[string]string{
		"<!--for: bot -->":  "line 2: malformed for: tag",
		"<!--/for-->":       "line 2: malformed for: tag",
		"<!-- for bot -->":  "line 2: malformed for: tag",
		"<!-- for: bot":     "line 2: malformed for: tag",
		"   <!-- /for -->x": "line 2: malformed for: tag",
	}
	for line, want := range cases {
		src := "text\n" + line + "\n"
		for name, f := range map[string]func([]byte) ([]byte, error){
			"Render": func(b []byte) ([]byte, error) { return Render(b, View{Person: true}) },
			"RenderBody": func(b []byte) ([]byte, error) {
				return RenderBody(b, View{Person: true})
			},
		} {
			_, err := f([]byte(src))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s(%q) = %v, want %q", name, line, err, want)
			}
		}
		if err := LintTags([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("LintTags(%q) = %v, want %q", line, err, want)
		}
	}
	// A malformed tag inside a fence is ordinary text.
	if err := LintTags([]byte("```\n<!--for: bot -->\n```\n")); err != nil {
		t.Errorf("a malformed tag in a fence: %v", err)
	}
}

// TestAudienceView: the install audiences map to their views, and an unknown one is refused.
func TestAudienceView(t *testing.T) {
	cases := map[string]struct {
		v      View
		render bool
	}{
		"":                   {View{Person: true}, true},
		"person":             {View{Person: true}, true},
		"bot-none":           {View{Level: "none"}, true},
		"bot-read":           {View{Level: "read"}, true},
		"bot-creator":        {View{Level: "creator"}, true},
		"bot-creator-device": {View{Level: "creator", Device: true}, true},
		"raw":                {View{}, false},
	}
	for in, want := range cases {
		v, render, err := audienceView(in)
		if err != nil {
			t.Errorf("audienceView(%q): %v", in, err)
			continue
		}
		if v != want.v || render != want.render {
			t.Errorf("audienceView(%q) = %+v, %t; want %+v, %t", in, v, render, want.v, want.render)
		}
	}
	if _, _, err := audienceView("bot"); err == nil ||
		!strings.Contains(err.Error(), "bot-none") || !strings.Contains(err.Error(), "raw") {
		t.Errorf("an unknown audience: %v", err)
	}
}
