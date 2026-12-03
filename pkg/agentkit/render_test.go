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
	"bot creator":        {Level: "creator"},
	"bot creator device": {Level: "creator", Device: true},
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
	tokens := []string{"person", "bot", "none", "read", "creator", "device", "nodevice", "host"}
	want := map[string][]string{
		"person":             {"person"},
		"bot none":           {"bot", "none"},
		"bot read":           {"bot", "read"},
		"bot creator":        {"bot", "creator", "nodevice"},
		"bot creator device": {"bot", "creator", "device"},
		"bot creator host":   {"bot", "creator", "nodevice", "host"},
		"bot read host":      {"bot", "read", "host"},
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
		{"read, which has no device flag", View{Level: "read"}, ""},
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
