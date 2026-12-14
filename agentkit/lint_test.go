package agentkit

// The kit lint: frontmatter, size, links, scripts and banned text of every skill under skills/.
// Its 'Bot mode' heading check is stricter than the kit's Python lint on purpose: it requires a real
// heading outside a fenced code block.

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	agentkitplugin "github.com/teknoir/cli/agentkit/internal/plugin"
	render "github.com/teknoir/cli/pkg/agentkit"
)

// kitVersion is the version every skill's metadata.teknoir-kit-version must carry: the package's Version.
const kitVersion = Version

var (
	// nameRE is a skill name: lower-case words joined by single dashes.
	nameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	// linkRE finds the target of a markdown link.
	linkRE = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	// codePathRE finds a backticked path into the skill's own folders.
	codePathRE = regexp.MustCompile("`((?:scripts|references|templates|assets)/[^`\\s]+)`")
	// botModeHeadingRE finds a heading that names bot mode.
	botModeHeadingRE = regexp.MustCompile(`(?i)^#{1,6}[ \t]+.*\bbot mode\b`)
	// frontmatterKeys are the only keys a SKILL.md frontmatter may carry.
	frontmatterKeys = []string{"name", "description", "license", "metadata"}
)

// bannedText is a phrase no kit file may contain, and why.
type bannedText struct {
	re  *regexp.Regexp
	why string
}

// bannedTexts are the phrases no kit file may contain, each with the reason it is refused.
var bannedTexts = []bannedText{
	{regexp.MustCompile(`Claude Code`), "names a product: write 'your agent' or 'the TeknoirBot agent'"},
	{regexp.MustCompile(`\$\{CLAUDE_SKILL_DIR\}`), "agent-specific variable: use paths relative to the skill directory"},
	{regexp.MustCompile(`bot mqtt-token`), "superseded: use `tnctl mqtt stream`"},
	{regexp.MustCompile(`tnctl (robot|device) get\b`), "no such command: `tnctl robot <name>` / `tnctl device <name>`"},
	{regexp.MustCompile(`tnctl robot types\b`), "no such command: `tnctl api GET <ns>/types`"},
	{regexp.MustCompile(`/var/lib/teknoirbot`), "stale key path: `$TNCTL_BOT_KEY_FILE` (/run/teknoirbot/key on a bot)"},
	{regexp.MustCompile(`tnctl inspect (pods|events)\b`), "no such command: `tnctl inspect pod|logs|release`"},
	{regexp.MustCompile(`\bteknoir\.(cloud|online|airgapped)\b`), "hard-coded platform domain: write <domain>"},
	{regexp.MustCompile(`\btnctl\s+(-o|--output|-n|--namespace|-d|--domain|--config)\b`), "global flag before the subcommand: permission rules match `tnctl <cmd> <sub>` prefixes"},
}

// TestSkillsAreWellFormed lints the skills that ship with the kit.
func TestSkillsAreWellFormed(t *testing.T) {
	if _, err := fs.Stat(os.DirFS("."), "skills"); err != nil {
		t.Skip("no skills/ next to the test")
	}
	for _, problem := range lintSkills(os.DirFS(".")) {
		t.Error(problem)
	}
}

// TestAppKeyNeedsTheBotName: teknoirbot-app-key writes the Secret a relay reads with, and the relay
// filters the platform's stream by TEKNOIRBOT_NAME and TEKNOIRBOT_NAMESPACE. Without them it must
// stop before touching the cluster rather than write a Secret with a made-up name.
func TestAppKeyNeedsTheBotName(t *testing.T) {
	const script = "skills/teknoir-mqtt-streams/scripts/teknoirbot-app-key"
	content, err := os.ReadFile(filepath.FromSlash(script))
	if err != nil {
		t.Skipf("no %s next to the test: %v", script, err)
	}
	if bash, lookErr := exec.LookPath("bash"); lookErr != nil {
		t.Log("bash is not installed: the script's syntax is not checked")
	} else if out, runErr := exec.Command(bash, "-n", filepath.FromSlash(script)).CombinedOutput(); runErr != nil {
		t.Fatalf("bash -n %s: %v\n%s", script, runErr, out)
	}
	const want = "TEKNOIRBOT_NAME and TEKNOIRBOT_NAMESPACE must be set (they are in the council pod)"
	if !strings.Contains(string(content), want) {
		t.Errorf("%s does not say %q", script, want)
	}
	// No made-up default for either: an empty name writes a Secret the relay cannot filter by.
	for _, madeUp := range []string{":-<bot>", ":-<teamspace>"} {
		if strings.Contains(string(content), madeUp) {
			t.Errorf("%s still defaults a name with %q", script, madeUp)
		}
	}
}

// lintSkills checks every skill directory under skills/ in fsys, which is rooted at agentkit.
func lintSkills(fsys fs.FS) []string {
	var problems []string
	entries, err := fs.ReadDir(fsys, "skills")
	if err != nil {
		return []string{fmt.Sprintf("skills/: %v", err)}
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		problems = append(problems, lintSkill(fsys, name)...)
	}
	return problems
}

// lintSkill checks one skill directory and its files.
func lintSkill(fsys fs.FS, name string) []string {
	var problems []string
	skillDir := path.Join("skills", name)
	skillMD := path.Join(skillDir, "SKILL.md")
	text, err := fs.ReadFile(fsys, skillMD)
	if err != nil {
		return []string{fmt.Sprintf("%s: SKILL.md missing", name)}
	}
	label := fmt.Sprintf("%s/SKILL.md", name)

	fm, err := parseFrontmatter(text)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", label, err)}
	}

	// Keys: exactly the four allowed ones.
	for _, key := range frontmatterKeys {
		if _, ok := fm[key]; !ok {
			problems = append(problems, fmt.Sprintf("%s: key missing: %s", label, key))
		}
	}
	var extra []string
	for key := range fm {
		allowed := false
		for _, k := range frontmatterKeys {
			if key == k {
				allowed = true
			}
		}
		if !allowed {
			extra = append(extra, key)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		problems = append(problems, fmt.Sprintf("%s: keys not allowed: %v", label, extra))
	}

	// name equals the directory and is a valid skill name.
	if got, ok := fm["name"].(string); !ok || got != name || !nameRE.MatchString(name) || len(name) > 64 {
		problems = append(problems, fmt.Sprintf("%s: name must equal the directory and match %s", label, nameRE.String()))
	}

	// description: 1-1024 characters, no angle brackets.
	description, isString := fm["description"].(string)
	if !isString || utf8.RuneCountInString(description) < 1 || utf8.RuneCountInString(description) > 1024 {
		problems = append(problems, fmt.Sprintf("%s: description must be a string of 1-1024 characters", label))
	} else if strings.ContainsAny(description, "<>") {
		problems = append(problems, fmt.Sprintf("%s: description must not contain < or >", label))
	}

	if license, ok := fm["license"].(string); !ok || license != "Apache-2.0" {
		problems = append(problems, fmt.Sprintf("%s: license must be Apache-2.0", label))
	}

	if !hasKitVersion(fm["metadata"]) {
		problems = append(problems, fmt.Sprintf("%s: metadata.teknoir-kit-version must be the string %q", label, kitVersion))
	}

	// Under 500 lines, and a bot mode section.
	lines := strings.Count(string(text), "\n")
	if !strings.HasSuffix(string(text), "\n") {
		lines++
	}
	if lines >= 500 {
		problems = append(problems, fmt.Sprintf("%s: %d lines, must be under 500", label, lines))
	}
	if !hasBotModeHeading(string(text)) {
		problems = append(problems, fmt.Sprintf("%s: no 'Bot mode' heading", label))
	}

	// Links and backticked paths in SKILL.md, resolved from the skill directory.
	for _, target := range skillTargets(text, true) {
		problems = append(problems, checkLink(fsys, skillDir, label, target)...)
	}

	// Everything else in the skill.
	walkErr := fs.WalkDir(fsys, skillDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := relTo(skillDir, p)
		if relErr != nil {
			return relErr
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				problems = append(problems, fmt.Sprintf("%s/%s: no __pycache__ in a skill (it would be embedded in tnctl)", name, rel))
			}
			return nil
		}
		if strings.HasSuffix(rel, ".pyc") || strings.HasSuffix(rel, ".pyo") {
			problems = append(problems, fmt.Sprintf("%s/%s: no compiled Python in a skill", name, rel))
			return nil
		}
		// SKILL.md's own links were checked above, from the skill directory; its text is checked below
		// like every other file's.
		if rel != "SKILL.md" && strings.HasSuffix(rel, ".md") {
			// A reference's links resolve from the reference's own directory.
			text, readErr := fs.ReadFile(fsys, p)
			if readErr != nil {
				return readErr
			}
			for _, target := range skillTargets(text, false) {
				if external(target) {
					continue
				}
				resolved := path.Join(path.Dir(rel), stripAnchor(target))
				problems = append(problems, checkLink(fsys, skillDir, fmt.Sprintf("%s/%s", name, rel), resolved)...)
			}
		}
		if strings.HasPrefix(rel, "scripts/") {
			content, readErr := fs.ReadFile(fsys, p)
			if readErr != nil {
				return readErr
			}
			if !strings.HasPrefix(string(content), "#!") {
				problems = append(problems, fmt.Sprintf("%s/%s: a script must start with #!", name, rel))
			}
		}
		problems = append(problems, lintText(fsys, p, fmt.Sprintf("%s/%s", name, rel))...)
		return nil
	})
	if walkErr != nil {
		problems = append(problems, fmt.Sprintf("%s: %v", name, walkErr))
	}
	return problems
}

// parseFrontmatter splits a SKILL.md into its frontmatter map. The frontmatter must start on line 1
// and be one YAML map.
func parseFrontmatter(text []byte) (map[string]any, error) {
	lines := strings.Split(string(text), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, fmt.Errorf("frontmatter must start on line 1 with ---")
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "---" {
			continue
		}
		var doc any
		if err := yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &doc); err != nil {
			return nil, fmt.Errorf("frontmatter is not valid YAML: %v", err)
		}
		if doc == nil {
			return map[string]any{}, nil
		}
		fm, ok := doc.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("frontmatter is not a map")
		}
		return fm, nil
	}
	return nil, fmt.Errorf("frontmatter has no closing ---")
}

// hasKitVersion reports whether metadata is a map whose teknoir-kit-version is the kit version string.
func hasKitVersion(metadata any) bool {
	md, ok := metadata.(map[string]any)
	if !ok {
		return false
	}
	version, ok := md["teknoir-kit-version"].(string)
	return ok && version == kitVersion
}

// hasBotModeHeading reports whether text has a heading that names bot mode, outside a fenced code
// block.
func hasBotModeHeading(text string) bool {
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if !inFence && botModeHeadingRE.MatchString(line) {
			return true
		}
	}
	return false
}

// skillTargets returns the markdown link targets of text, and withPaths also its backticked paths into
// the skill's own folders.
func skillTargets(text []byte, withPaths bool) []string {
	seen := map[string]bool{}
	var targets []string
	for _, match := range linkRE.FindAllStringSubmatch(string(text), -1) {
		if !seen[match[1]] {
			seen[match[1]] = true
			targets = append(targets, match[1])
		}
	}
	if withPaths {
		for _, match := range codePathRE.FindAllStringSubmatch(string(text), -1) {
			if !seen[match[1]] {
				seen[match[1]] = true
				targets = append(targets, match[1])
			}
		}
	}
	sort.Strings(targets)
	return targets
}

// external reports a link target that is not a file path: an anchor, a web link or a mail link.
func external(t string) bool {
	return strings.HasPrefix(t, "#") || strings.HasPrefix(t, "http://") ||
		strings.HasPrefix(t, "https://") || strings.HasPrefix(t, "mailto:")
}

// checkLink reports a target that is missing, or that points outside the skill other than to a file of
// a sibling skill. target is relative to skillDir.
func checkLink(fsys fs.FS, skillDir, label, target string) []string {
	if target == "" || external(target) {
		return nil
	}
	target = stripAnchor(target)
	if target == "" {
		return nil
	}
	full := path.Clean(path.Join(skillDir, target))
	if full == skillDir || strings.HasPrefix(full, skillDir+"/") {
		if !exists(fsys, full) {
			return []string{fmt.Sprintf("%s: link or path %s does not exist in the skill", label, target)}
		}
		return nil
	}
	skillsRoot := path.Dir(skillDir)
	if !strings.HasPrefix(full, skillsRoot+"/") {
		return []string{fmt.Sprintf("%s: link %s leaves the skill and is not ../<sibling skill>/<file>", label, target)}
	}
	rel := strings.TrimPrefix(full, skillsRoot+"/")
	parts := strings.SplitN(rel, "/", 2)
	if len(parts) < 2 || !nameRE.MatchString(parts[0]) {
		return []string{fmt.Sprintf("%s: link %s leaves the skill and is not ../<sibling skill>/<file>", label, target)}
	}
	if !exists(fsys, full) {
		return []string{fmt.Sprintf("%s: link %s names a sibling skill file that does not exist", label, target)}
	}
	return nil
}

// lintText reports the banned phrases of every line of a file.
func lintText(fsys fs.FS, p, label string) []string {
	content, err := fs.ReadFile(fsys, p)
	if err != nil {
		return []string{fmt.Sprintf("%s: %v", label, err)}
	}
	if !utf8.Valid(content) {
		return []string{fmt.Sprintf("%s: not UTF-8 text", label)}
	}
	var problems []string
	for i, line := range strings.Split(string(content), "\n") {
		for _, b := range bannedTexts {
			if b.re.MatchString(line) {
				snippet := strings.TrimSpace(line)
				if utf8.RuneCountInString(snippet) > 100 {
					snippet = string([]rune(snippet)[:100])
				}
				problems = append(problems, fmt.Sprintf("%s:%d: %s: %s", label, i+1, b.why, snippet))
			}
		}
	}
	return problems
}

// exists reports whether fsys has an entry at p.
func exists(fsys fs.FS, p string) bool {
	_, err := fs.Stat(fsys, p)
	return err == nil
}

// stripAnchor drops a link's #fragment.
func stripAnchor(target string) string {
	if i := strings.Index(target, "#"); i >= 0 {
		return target[:i]
	}
	return target
}

// TestK3sAppsSkillMatchesSharedDesktop checks that teknoir-k3s-apps documents shared-desktop
// containerd builds and keyless MQTT relay, and does not carry stale two-pod contradictions.
func TestK3sAppsSkillMatchesSharedDesktop(t *testing.T) {
	if _, err := fs.Stat(os.DirFS("."), "skills"); err != nil {
		t.Skip("no skills/ next to the test")
	}
	text, err := fs.ReadFile(os.DirFS("."), "skills/teknoir-k3s-apps/SKILL.md")
	if err != nil {
		t.Fatalf("skills/teknoir-k3s-apps/SKILL.md: %v", err)
	}
	body := string(text)
	for _, banned := range []string{"Only the council pod may connect", "There is no browser", "not that 20 GiB", "ask for approval", "permission rules"} {
		if strings.Contains(body, banned) {
			t.Errorf("skills/teknoir-k3s-apps/SKILL.md contains stale text %q", banned)
		}
	}
	for _, want := range []string{"teknoir.local/", "imagePullPolicy: Never", "teknoirbot-build", "teknoirbot-mqtt-relay", "Chromium"} {
		if !strings.Contains(body, want) {
			t.Errorf("skills/teknoir-k3s-apps/SKILL.md missing expected shared-desktop guidance %q", want)
		}
	}
}

// TestLintCatchesBadSkills runs the checker over in-memory skills: each bad one must be reported, and a
// good one, with a link to a sibling skill, must pass.
func TestLintCatchesBadSkills(t *testing.T) {
	// goodSkillMD builds a SKILL.md for skill name with a body appended after the bot mode section.
	goodSkillMD := func(name, body string) string {
		return fmt.Sprintf(`---
name: %s
description: A test skill whose description says what it does and when to use it, in one sentence long enough to be realistic.
license: Apache-2.0
metadata:
  teknoir-kit-version: "%s"
---

# %s

Paths in this skill are relative to this skill's directory.

## Bot mode

Nothing differs in this skill.

%s
`, name, kitVersion, name, body)
	}
	// withFrontmatter builds a SKILL.md around an explicit frontmatter block.
	withFrontmatter := func(frontmatter string) string {
		return "---\n" + frontmatter + "---\n\n# a\n\n## Bot mode\n\nNothing.\n"
	}
	const goodFrontmatter = `name: a
description: A test skill whose description says what it does and when to use it, in one sentence long enough to be realistic.
license: Apache-2.0
metadata:
  teknoir-kit-version: "` + kitVersion + `"
`

	padTo := func(s string, n int) string { return s + strings.Repeat("p\n", n-strings.Count(s, "\n")) }
	descOf := func(n int) string {
		return withFrontmatter(strings.Replace(goodFrontmatter,
			"description: A test skill whose description says what it does and when to use it, in one sentence long enough to be realistic.",
			"description: "+strings.Repeat("x", n), 1))
	}

	tests := []struct {
		name    string
		files   map[string]string
		wantErr string // a substring of the problem; "" means the skill must pass
	}{
		{
			name: "good skill with a sibling link",
			files: map[string]string{
				"skills/a/SKILL.md":           goodSkillMD("a", "See [b](../b/SKILL.md) and [more](references/more.md)."),
				"skills/a/references/more.md": "More detail; it links back to [the skill](../SKILL.md), [docs](https://example.com/a#b), [mail](mailto:a@b.c) and [top](#top).\n",
				"skills/b/SKILL.md":           goodSkillMD("b", ""),
			},
		},
		{
			name:    "missing key",
			files:   map[string]string{"skills/a/SKILL.md": withFrontmatter(strings.Replace(goodFrontmatter, "license: Apache-2.0\n", "", 1))},
			wantErr: "key missing: license",
		},
		{
			name:    "extra key",
			files:   map[string]string{"skills/a/SKILL.md": withFrontmatter(goodFrontmatter + "compatibility: needs tnctl\n")},
			wantErr: "keys not allowed",
		},
		{
			name:    "name is not the directory",
			files:   map[string]string{"skills/a/SKILL.md": withFrontmatter(strings.Replace(goodFrontmatter, "name: a\n", "name: c\n", 1))},
			wantErr: "name must equal the directory",
		},
		{
			name:    "1025-character description",
			files:   map[string]string{"skills/a/SKILL.md": descOf(1025)},
			wantErr: "description must be a string of 1-1024",
		},
		{
			name:  "1024-character description",
			files: map[string]string{"skills/a/SKILL.md": descOf(1024)},
		},
		{
			name:    "500 lines",
			files:   map[string]string{"skills/a/SKILL.md": padTo(withFrontmatter(goodFrontmatter), 500)},
			wantErr: "500 lines, must be under 500",
		},
		{
			name:  "499 lines",
			files: map[string]string{"skills/a/SKILL.md": padTo(withFrontmatter(goodFrontmatter), 499)},
		},
		{
			name: "## Robot modes only",
			files: map[string]string{"skills/a/SKILL.md": strings.Replace(
				withFrontmatter(goodFrontmatter), "## Bot mode", "## Robot modes only", 1)},
			wantErr: "no 'Bot mode' heading",
		},
		{
			name: "bot mode only in a fenced comment",
			files: map[string]string{"skills/a/SKILL.md": strings.Replace(
				withFrontmatter(goodFrontmatter), "## Bot mode", "```\n# bot mode\n```", 1)},
			wantErr: "no 'Bot mode' heading",
		},
		{
			name:    "dead link",
			files:   map[string]string{"skills/a/SKILL.md": goodSkillMD("a", "See [more](references/none.md).")},
			wantErr: "does not exist in the skill",
		},
		{
			name: "dead sibling link",
			files: map[string]string{
				"skills/a/SKILL.md":     goodSkillMD("a", "See [other](../other/x.md)."),
				"skills/other/SKILL.md": goodSkillMD("other", ""),
			},
			wantErr: "sibling skill file that does not exist",
		},
		{
			name:    "link out of skills",
			files:   map[string]string{"skills/a/SKILL.md": goodSkillMD("a", "See [x](../../x.md).")},
			wantErr: "leaves the skill",
		},
		{
			name:    "banned phrase",
			files:   map[string]string{"skills/a/SKILL.md": goodSkillMD("a", "Start it in Claude Code.")},
			wantErr: "names a product",
		},
		{
			name: "script without a shebang",
			files: map[string]string{
				"skills/a/SKILL.md":       goodSkillMD("a", "Run `scripts/run.sh`."),
				"skills/a/scripts/run.sh": "echo hi\n",
			},
			wantErr: "must start with #!",
		},
		{
			name: "compiled python in a skill",
			files: map[string]string{
				"skills/a/SKILL.md":                  goodSkillMD("a", ""),
				"skills/a/scripts/__pycache__/x.pyc": "x",
			},
			wantErr: "no __pycache__ in a skill",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			for name, content := range tc.files {
				fsys[name] = &fstest.MapFile{Data: []byte(content)}
			}
			problems := lintSkills(fsys)
			if tc.wantErr == "" {
				for _, problem := range problems {
					t.Errorf("unexpected problem: %s", problem)
				}
				return
			}
			for _, problem := range problems {
				if strings.Contains(problem, tc.wantErr) {
					return
				}
			}
			t.Errorf("no problem contains %q; got %v", tc.wantErr, problems)
		})
	}
}

// relTo returns target relative to base; both are slash paths inside fsys.
func relTo(base, target string) (string, error) {
	base = path.Clean(base)
	target = path.Clean(target)
	if base == target {
		return ".", nil
	}
	if !strings.HasPrefix(target, base+"/") {
		return "", fmt.Errorf("%s is not below %s", target, base)
	}
	return strings.TrimPrefix(target, base+"/"), nil
}

// kitAudienceViews are the readers every kit markdown file is written for: a person's agent and a
// TeknoirBot at each access level, device access on and off, and with root on its own computer.
var kitAudienceViews = []struct {
	name string
	view render.View
}{
	{"person", render.View{Person: true}},
	{"bot none", render.View{Level: "none"}},
	{"bot read", render.View{Level: "read"}},
	{"bot creator", render.View{Level: "creator"}},
	{"bot creator with device access", render.View{Level: "creator", Device: true}},
	{"bot creator with device access and root on its own computer", render.View{Level: "creator", Device: true, Host: true}},
}

// kitMarkdown is every markdown file whose passages may carry audience tags: the skills, and the
// AGENTS.md snippet.
func kitMarkdown(t *testing.T) []string {
	t.Helper()
	var files []string
	err := fs.WalkDir(FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		switch {
		case strings.HasSuffix(p, "/AGENTS.snippet.md") || p == "AGENTS.snippet.md":
			files = append(files, p)
		case strings.HasPrefix(p, "skills/") && strings.HasSuffix(p, ".md"):
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("the embedded kit has no markdown file to check")
	}
	sort.Strings(files)
	return files
}

// TestKitTagsLint: every markdown file of the embedded kit carries well-formed audience tags.
func TestKitTagsLint(t *testing.T) {
	for _, name := range kitMarkdown(t) {
		data, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := render.LintTags(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestKitRendersPerAudience: every kit markdown file renders for every reader the kit is written for
// - a person's agent, and a TeknoirBot at each access level - and no tag line survives the render.
func TestKitRendersPerAudience(t *testing.T) {
	for _, name := range kitMarkdown(t) {
		data, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, tc := range kitAudienceViews {
			got, err := render.Render(data, tc.view)
			if err != nil {
				t.Errorf("%s for the %s view: %v", name, tc.name, err)
				continue
			}
			if line := tagLine(got); line != "" {
				t.Errorf("%s for the %s view: an unrendered tag line: %q", name, tc.name, line)
			}
		}
	}
}

// tagLine returns the first line of text that is or looks like an audience tag outside a fenced code
// block, or "" when there is none.
func tagLine(text []byte) string {
	inFence := false
	for _, line := range strings.Split(string(text), "\n") {
		s := strings.TrimSpace(line)
		if _, ok := fenceStart(s); ok {
			// Markdown allows mixed fence styles, but every block in the kit uses one character, so a
			// plain toggle tracks the fences here.
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(s, "<!--") && strings.Contains(s, "for") {
			return line
		}
	}
	return ""
}

// fenceStart reports whether line opens or closes a fenced code block: three or more backticks or
// tildes after optional spaces.
func fenceStart(s string) (byte, bool) {
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, false
	}
	ch := s[0]
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return ch, n >= 3
}

// rendered reads the embedded kit file name and renders it for the view, failing the test on error.
func rendered(t *testing.T, name string, view render.View) string {
	t.Helper()
	data, err := fs.ReadFile(FS, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	got, err := render.Render(data, view)
	if err != nil {
		t.Fatalf("%s for the %s view: %v", name, viewLabel(view), err)
	}
	return string(got)
}

// viewLabel names a view for a message.
func viewLabel(view render.View) string {
	switch {
	case view.Person:
		return "person"
	case view.Device:
		return "bot creator with device access"
	case view.Level == "creator":
		return "bot creator without device access"
	default:
		return "bot " + view.Level
	}
}

// TestKitAudienceText checks that the passages tagged for one audience say what is true for it.
func TestKitAudienceText(t *testing.T) {
	person := render.View{Person: true}
	none := render.View{Level: "none"}
	read := render.View{Level: "read"}
	nodevice := render.View{Level: "creator"}
	device := render.View{Level: "creator", Device: true}

	const kitSkills = "skills/"
	platformSkill := kitSkills + "teknoir-platform/SKILL.md"
	configSkill := kitSkills + "teknoir-config/SKILL.md"

	t.Run("platform: device commands at Act as me with device access", func(t *testing.T) {
		got := rendered(t, platformSkill, device)
		for _, want := range []string{"## Device commands (Act as me)", "tnctl exec", "tnctl port-forward", "tnctl wg status"} {
			if !strings.Contains(got, want) {
				t.Errorf("the device view of %s does not contain %q", platformSkill, want)
			}
		}
		i := strings.Index(got, "## Device commands (Act as me)")
		if i < 0 {
			t.Fatalf("the device view of %s has no device-command section", platformSkill)
		}
		for _, want := range []string{"tnctl exec", "--timeout", "10m", "--for", "tnctl approval wait", "tb-*", "&"} {
			if !strings.Contains(got[i:], want) {
				t.Errorf("the device-command section of %s does not contain %q", platformSkill, want)
			}
		}
		for _, banned := range []string{"Device shells are not available to a bot", "which an agent never runs"} {
			if strings.Contains(got, banned) {
				t.Errorf("the device view of %s still says %q", platformSkill, banned)
			}
		}
	})

	t.Run("platform: the person still runs the device commands", func(t *testing.T) {
		got := rendered(t, platformSkill, person)
		for _, want := range []string{"tnctl ssh", "tnctl exec", "An agent never runs it: give the person the command."} {
			if !strings.Contains(got, want) {
				t.Errorf("the person view of %s does not contain %q", platformSkill, want)
			}
		}
		if strings.Contains(got, "## Device commands (Act as me)") {
			t.Errorf("the person view of %s carries the bot's device-command section", platformSkill)
		}
	})

	t.Run("platform: read points at Act as me", func(t *testing.T) {
		got := rendered(t, platformSkill, read)
		for _, want := range []string{"Act as me", "tnctl exec", "lets you run it"} {
			if !strings.Contains(got, want) {
				t.Errorf("the read view of %s does not contain %q", platformSkill, want)
			}
		}
		if strings.Contains(got, "## Device commands (Act as me)") {
			t.Errorf("the read view of %s carries the bot's device-command section", platformSkill)
		}
	})

	t.Run("platform: nodevice says device access is not enabled", func(t *testing.T) {
		got := rendered(t, platformSkill, nodevice)
		if !strings.Contains(got, "not enabled on this platform yet") {
			t.Errorf("the creator-without-device view of %s does not say device access is not enabled yet", platformSkill)
		}
	})

	t.Run("nodevice wording in council and the AGENTS.md snippet", func(t *testing.T) {
		for _, name := range []string{kitSkills + "teknoir-council/SKILL.md", "AGENTS.snippet.md"} {
			if got := rendered(t, name, nodevice); !strings.Contains(got, "not enabled on this platform yet") {
				t.Errorf("the creator-without-device view of %s does not say device access is not enabled yet", name)
			}
		}
	})

	t.Run("platform: off reads only what the person could run", func(t *testing.T) {
		got := rendered(t, platformSkill, none)
		for _, want := range []string{"you run no device command", "read only what the person could run"} {
			if !strings.Contains(got, want) {
				t.Errorf("the off view of %s does not contain %q", platformSkill, want)
			}
		}
	})

	t.Run("config: applied and ready at Act as me with device access", func(t *testing.T) {
		got := rendered(t, configSkill, device)
		if strings.Contains(got, "**refused**") {
			t.Errorf("the device view of %s still refuses a wait level", configSkill)
		}
		if !strings.Contains(got, "--wait=applied") {
			t.Errorf("the device view of %s does not name --wait=applied", configSkill)
		}
	})

	t.Run("config: applied and ready refused at Read only", func(t *testing.T) {
		got := rendered(t, configSkill, read)
		if !strings.Contains(got, "**refused**") {
			t.Errorf("the read view of %s does not call a wait level refused", configSkill)
		}
	})
}

// TestPluginTreeInSync: plugin/teknoir must be the kit as the person sees it, byte for byte, with the
// same modes. The marketplace serves that tree, so a plugin install reads the rendered kit; an edit
// to the kit without regenerating the tree would show every audience's blocks at once.
func TestPluginTreeInSync(t *testing.T) {
	const (
		rel = "../plugin/teknoir"
		fix = "run go run ./agentkit/internal/genplugin"
	)
	want, err := agentkitplugin.Build(FS)
	if err != nil {
		t.Fatalf("build the plugin tree: %v", err)
	}
	got := map[string]fs.FileInfo{}
	err = filepath.WalkDir(rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(rel, p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(name)] = info
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v: %s", rel, err, fix)
	}
	for name, f := range want {
		info, ok := got[name]
		if !ok {
			t.Errorf("%s: missing from %s: %s", name, rel, fix)
			continue
		}
		if info.Mode().Perm() != f.Mode {
			t.Errorf("%s: mode %v, the kit installs it %v: %s", name, info.Mode().Perm(), f.Mode, fix)
		}
		data, err := os.ReadFile(filepath.Join(rel, filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !bytes.Equal(data, f.Data) {
			t.Errorf("%s: differs from the kit rendered for the person: %s", name, fix)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: not in the kit: %s", name, fix)
		}
	}
}

// platformQuotes are the sentences a guide may quote that the platform says, not tnctl: their text
// lives in Backstage and wg-hub, so the Go sources of this repo cannot carry them.
var platformQuotes = map[string]string{
	"A TeknoirBot may not use this endpoint.":                                "a Backstage bot route's 403 (device_backend)",
	"The Shell of <robot> is off. Ask a person to turn it on in the portal.": "the fleet API's terminal_off answer",
	"This would make the <robot>'s Device N KiB. At most 1228 KiB (1.2 MiB) fits, because the cluster stores a Device in at most 1.5 MiB. Remove something first.": "Backstage's config size check",
	"valuesContent is too large (N characters, at most 65536).": "Backstage's config size check",
	"The note can be at most 512 characters.":                   "Backstage's note check",
}

// refusalMarkers mark a quoted sentence as a tnctl refusal rather than an example or a description.
var refusalMarkers = []string{
	"is not available to", "cannot run", "run only inside", "at most", "is off", "needs a device shell", "not enabled",
}

// TestSkillRefusalQuotesExist: a guide that quotes a tnctl refusal must quote one tnctl still prints.
// A sentence that lives only in a guide is drift: a model told to match on it will not recognise the
// real refusal. A quote written `"<command>" is not available …` is checked from its first sentence
// after the command (the command itself is `%q` in the Go source).
func TestSkillRefusalQuotesExist(t *testing.T) {
	names := kitMarkdown(t)
	if len(names) == 0 {
		t.Skip("no skills/ next to the test")
	}
	src, err := goSources("..")
	if err != nil {
		t.Fatalf("read the Go sources: %v", err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, quote := range quotedRefusals(string(data)) {
			if _, ok := platformQuotes[quote]; ok {
				continue
			}
			if !quotedSentenceIn(quote, src) {
				t.Errorf("%s quotes %q, which no Go source prints: quote the real refusal, or describe the exit code only", name, quote)
			}
		}
	}
}

// quotedRefusals is every single-line code span of a markdown text that is a whole sentence naming a
// refusal, outside a fenced code block. A sentence ends with "." and carries one of refusalMarkers.
func quotedRefusals(text string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if _, ok := fenceStart(strings.TrimSpace(line)); ok {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, loc := range codeSpan.FindAllStringSubmatchIndex(line, -1) {
			s := line[loc[2]:loc[3]]
			// A whole sentence: it ends with a full stop, inside the span or right after it.
			if len(s) < 24 || (!strings.HasSuffix(s, ".") && !strings.HasPrefix(line[loc[1]:], ".")) {
				continue
			}
			for _, marker := range refusalMarkers {
				if strings.Contains(s, marker) {
					out = append(out, s)
					break
				}
			}
		}
	}
	return out
}

// codeSpan matches one inline code span of a line.
var codeSpan = regexp.MustCompile("`([^`\\n]+)`")

// quotedSentenceIn reports whether the sentence of quote is in src: the quote as it is, or the part
// after its last double quote (a quote that begins with the command, which the source writes as %q).
func quotedSentenceIn(quote, src string) bool {
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	src = flat(src)
	cands := []string{quote}
	if i := strings.LastIndex(quote, `"`); i >= 0 {
		cands = append(cands, quote[i+1:])
	}
	for _, c := range cands {
		if c = strings.TrimSpace(c); len(c) >= 24 && strings.Contains(src, flat(c)) {
			return true
		}
	}
	return false
}

// goSources is every non-test Go file of the module, joined: what the tnctl binary can print.
func goSources(root string) (string, error) {
	var b strings.Builder
	for _, dir := range []string{"cmd", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(data)
			b.WriteByte('\n')
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return b.String(), nil
}
