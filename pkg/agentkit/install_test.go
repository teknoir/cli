package agentkit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	kit "github.com/teknoir/cli/agentkit"
)

// testOpts is an install of the embedded kit into a home and a project of the test's own.
func testOpts(t *testing.T) (o *Options, home, project string) {
	t.Helper()
	home, project = t.TempDir(), t.TempDir()
	return &Options{
		FS: kit.FS, KitVersion: kit.Version, TnctlVersion: "test",
		Home: home, ProjectDir: project,
		Agents: []Agent{AgentClaude, AgentCodex, AgentOpencode},
	}, home, project
}

// readTree is every path below root with its mode and content, for before/after comparisons.
func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel] = fmt.Sprintf("%04o/", info.Mode().Perm())
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = fmt.Sprintf("%04o:%s", info.Mode().Perm(), b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func readManifestFile(t *testing.T, root string) manifest {
	t.Helper()
	m, err := readManifest(filepath.Join(root, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	return *m
}

func actionsOf(res *Result) []string {
	var out []string
	for _, a := range res.Actions {
		out = append(out, a.Action+" "+filepath.Base(filepath.Dir(a.Path))+"/"+filepath.Base(a.Path))
	}
	return out
}

const skillRel = "teknoir-platform/SKILL.md"

// kitSkill is the embedded SKILL.md as an install at the default audience (person) writes it.
func kitSkill(t *testing.T) []byte {
	t.Helper()
	b, err := fs.ReadFile(kit.FS, "skills/"+skillRel)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Render(b, View{Person: true})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInstallAgentsAndScopes(t *testing.T) {
	tests := []struct {
		name   string
		scope  Scope
		agents []Agent
		want   []string // skill roots, with the agent label recorded
	}{
		{"claude user", ScopeUser, []Agent{AgentClaude}, []string{"~/.claude/skills"}},
		{"codex user", ScopeUser, []Agent{AgentCodex}, []string{"~/.agents/skills"}},
		{"opencode user", ScopeUser, []Agent{AgentOpencode}, []string{"~/.agents/skills"}},
		{"all user", ScopeUser, []Agent{AgentClaude, AgentCodex, AgentOpencode}, []string{"~/.claude/skills", "~/.agents/skills"}},
		{"claude project", ScopeProject, []Agent{AgentClaude}, []string{"<project>/.claude/skills"}},
		{"codex project", ScopeProject, []Agent{AgentCodex}, []string{"<project>/.agents/skills"}},
		{"all project", ScopeProject, []Agent{AgentClaude, AgentCodex, AgentOpencode}, []string{"<project>/.claude/skills", "<project>/.agents/skills"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, home, project := testOpts(t)
			o.Scope, o.Agents = tc.scope, tc.agents
			res, err := Install(o)
			if err != nil {
				t.Fatal(err)
			}
			var roots []string
			for _, a := range res.Actions {
				if a.Action != ActionWrite {
					continue
				}
				// The root is the skills directory above the file, however deep the file is.
				dir := filepath.Dir(a.Path)
				for filepath.Base(dir) != "skills" && filepath.Dir(dir) != dir {
					dir = filepath.Dir(dir)
				}
				if len(roots) == 0 || roots[len(roots)-1] != dir {
					roots = append(roots, dir)
				}
			}
			if len(roots) != len(tc.want) {
				t.Fatalf("roots %v, want %v", roots, tc.want)
			}
			for i, w := range tc.want {
				want := strings.ReplaceAll(w, "~", home)
				want = strings.ReplaceAll(want, "<project>", project)
				if roots[i] != want {
					t.Errorf("root %d = %s, want %s", i, roots[i], want)
				}
				// The file, and its mode.
				p := filepath.Join(want, skillRel)
				st, err := os.Stat(p)
				if err != nil {
					t.Fatalf("%s: %v", p, err)
				}
				if st.Mode().Perm() != 0o644 {
					t.Errorf("%s mode %04o, want 0644", p, st.Mode().Perm())
				}
				if st, err := os.Stat(filepath.Dir(p)); err != nil || st.Mode().Perm() != 0o755 {
					t.Errorf("%s mode: %v %v", filepath.Dir(p), st, err)
				}
				// The manifest: the kit version, the tnctl, and the file's hash.
				m := readManifestFile(t, want)
				if m.KitVersion != kit.Version || m.Tnctl != "test" {
					t.Errorf("%s manifest %+v", want, m)
				}
				if got, want := m.Files[skillRel], hashOf(readFile(t, p)); got != want {
					t.Errorf("manifest hash %s, want %s", got, want)
				}
			}
			// Nothing was installed outside the roots.
			if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); err == nil {
				t.Error("install without --hooks wrote a settings file")
			}
			if _, err := os.Stat(filepath.Join(home, ".claude.json")); err == nil {
				t.Error("install without --mcp registered the MCP server")
			}
			// A second install changes nothing.
			before := readTree(t, home)
			res, err = Install(o)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range res.Actions {
				if a.Action != ActionKeep {
					t.Errorf("re-run: %s %s", a.Action, a.Path)
				}
			}
			if after := readTree(t, home); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Error("re-run changed the tree")
			}
		})
	}
}

// codex and opencode share one root, and it says so in the manifest.
func TestInstallSharedAgentsRoot(t *testing.T) {
	o, home, _ := testOpts(t)
	o.Agents = []Agent{AgentCodex, AgentOpencode}
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	agents := kitRootAgents(t, o)
	if len(agents) != 1 || agents[0] != "codex,opencode" {
		t.Errorf("root agents %v, want [codex,opencode]", agents)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); err == nil {
		t.Error("a claude directory was written for codex,opencode")
	}
	// One manifest, in the root both agents read.
	var manifests []string
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == manifestName {
			manifests = append(manifests, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(home, ".agents", "skills", manifestName)
	if len(manifests) != 1 || manifests[0] != shared {
		t.Errorf("the manifests %v, want only %s", manifests, shared)
	}
}

// kitRootAgents reads the agent label of each root the options visit: the label comes from the options,
// never from the manifest, which records no agent.
func kitRootAgents(t *testing.T, o *Options) []string {
	t.Helper()
	res, err := List(o)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range res.Roots {
		out = append(out, r.Agent)
	}
	return out
}

// An older kit's file, unchanged since it was installed, is upgraded.
func TestInstallUpgrade(t *testing.T) {
	o, home, _ := testOpts(t)
	o.Agents = []Agent{AgentClaude}
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".claude", "skills")
	target := filepath.Join(root, filepath.FromSlash(skillRel))
	// What an older kit wrote, and recorded.
	old := "---\nname: teknoir-platform\n---\nold\n"
	if err := os.WriteFile(target, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	m := readManifestFile(t, root)
	m.Files[skillRel] = hashOf(old)
	m.KitVersion = "0.0.9"
	if err := writeManifest(t, root, m); err != nil {
		t.Fatal(err)
	}
	res, err := Install(o)
	if err != nil {
		t.Fatal(err)
	}
	// The changed file is upgraded; every other kit file is kept as it is.
	upgrades := 0
	for _, a := range res.Actions {
		switch {
		case a.Action == ActionUpgrade && a.Path == target:
			upgrades++
		case a.Action != ActionKeep:
			t.Errorf("action %s %s, want keep", a.Action, a.Path)
		}
	}
	if upgrades != 1 {
		t.Fatalf("actions %v, want one upgrade of %s", actionsOf(res), target)
	}
	if got, want := readFile(t, target), string(kitSkill(t)); got != want {
		t.Errorf("file not upgraded: %q", got)
	}
	if m := readManifestFile(t, root); m.KitVersion != kit.Version || m.Files[skillRel] != hashOf(readFile(t, target)) {
		t.Errorf("manifest not updated: %+v", m)
	}
}

func writeManifest(t *testing.T, root string, m manifest) error {
	t.Helper()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, manifestName), append(b, '\n'), 0o644)
}

// A file the user changed is refused, the exit path is non-zero, and the rest of the install runs.
func TestInstallRefusesChangedFile(t *testing.T) {
	o, home, _ := testOpts(t)
	o.Scope = ScopeManaged
	o.ManagedDir = t.TempDir()
	o.Agents = []Agent{AgentClaude}
	// A kit of two skills, so one can be refused while the other is written.
	o.FS = managedKitWith(t, fstest.MapFS{
		"skills/a/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: a\n---\nx\n")},
		"skills/b/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: b\n---\ny\n")},
	})
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(o.ManagedDir, "skills", "a", "SKILL.md")
	if err := os.WriteFile(a, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The kit gains a skill while a is refused: the new one is still written.
	o.FS = managedKitWith(t, fstest.MapFS{
		"skills/a/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: a\n---\nx\n")},
		"skills/b/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: b\n---\ny\n")},
		"skills/c/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: c\n---\nz\n")},
	})
	res, err := Install(o)
	re, ok := Refused(err)
	if !ok {
		t.Fatalf("err %v, want a RefusedError", err)
	}
	if len(re.Paths) != 1 || re.Paths[0] != a {
		t.Errorf("refused %v", re.Paths)
	}
	if got := readFile(t, a); got != "mine\n" {
		t.Errorf("the changed file was written: %q", got)
	}
	if !hasAction(res, ActionRefuse, a) {
		t.Errorf("actions %v", actionsOf(res))
	}
	if !hasAction(res, ActionWrite, filepath.Join(o.ManagedDir, "skills", "c", "SKILL.md")) {
		t.Errorf("the rest of the install did not run: %v", actionsOf(res))
	}
	// --force overwrites it.
	o.Force = true
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, a); !strings.Contains(got, "name: a") {
		t.Errorf("--force did not overwrite: %q", got)
	}
	_ = home
}

func hasAction(res *Result, action, path string) bool {
	for _, a := range res.Actions {
		if a.Action == action && a.Path == path {
			return true
		}
	}
	return false
}

// A file the kit no longer has is deleted when it is unchanged, kept when the user changed it.
func TestInstallRemovedKitFile(t *testing.T) {
	o, _, _ := testOpts(t)
	o.Scope = ScopeManaged
	o.ManagedDir = t.TempDir()
	o.Agents = []Agent{AgentClaude}
	o.FS = managedKitWith(t, fstest.MapFS{
		"skills/a/SKILL.md": &fstest.MapFile{Data: []byte("a\n")},
		"skills/b/SKILL.md": &fstest.MapFile{Data: []byte("b\n")},
		"skills/c/SKILL.md": &fstest.MapFile{Data: []byte("c\n")},
	})
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	// The kit drops b, and the user changes c.
	o.FS = managedKitWith(t, fstest.MapFS{"skills/a/SKILL.md": &fstest.MapFile{Data: []byte("a\n")}})
	c := filepath.Join(o.ManagedDir, "skills", "c", "SKILL.md")
	if err := os.WriteFile(c, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Install(o)
	if err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(o.ManagedDir, "skills", "b", "SKILL.md")
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Errorf("the unchanged removed file was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(b)); !os.IsNotExist(err) {
		t.Errorf("the empty skill directory was kept: %v", err)
	}
	if got := readFile(t, c); got != "mine\n" {
		t.Errorf("the changed removed file was touched: %q", got)
	}
	if !hasAction(res, ActionDelete, b) || !hasAction(res, ActionKeep, c) {
		t.Errorf("actions %v", actionsOf(res))
	}
}

// --dry-run writes nothing at all.
func TestInstallDryRun(t *testing.T) {
	o, home, project := testOpts(t)
	o.DryRun = true
	o.MCP, o.Hooks = true, true
	before := []map[string]string{readTree(t, home), readTree(t, project)}
	res, err := Install(o)
	if err != nil {
		t.Fatal(err)
	}
	after := []map[string]string{readTree(t, home), readTree(t, project)}
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Error("--dry-run wrote something")
	}
	if len(res.Actions) == 0 || !hasNotAction(res, ActionKeep) {
		t.Errorf("the plan %v", actionsOf(res))
	}
	// A project-scope run with --agents-md does not create AGENTS.md either.
	o2, _, project2 := testOpts(t)
	o2.Scope, o2.Agents, o2.AgentsMD, o2.DryRun = ScopeProject, []Agent{AgentClaude}, true, true
	if _, err := Install(o2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project2, "AGENTS.md")); !os.IsNotExist(err) {
		t.Errorf("--dry-run wrote AGENTS.md: %v", err)
	}
}

func hasNotAction(res *Result, action string) bool {
	for _, a := range res.Actions {
		if a.Action == action {
			return false
		}
	}
	return true
}

// --managed installs the skills and the guard always, and touches nothing else; --hooks adds the
// settings entry to add by hand and writes nothing more.
func TestInstallManaged(t *testing.T) {
	for _, hooks := range []bool{false, true} {
		t.Run(fmt.Sprintf("hooks=%v", hooks), func(t *testing.T) {
			o, home, _ := testOpts(t)
			dir := t.TempDir()
			o.Scope, o.ManagedDir, o.Hooks = ScopeManaged, dir, hooks
			res, err := Install(o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "skills", "teknoir-platform", "SKILL.md")); err != nil {
				t.Error(err)
			}
			guard := filepath.Join(dir, "hooks", guardName)
			st, err := os.Stat(guard)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o755 {
				t.Errorf("guard mode %04o, want 0755", st.Mode().Perm())
			}
			if _, err := os.Stat(filepath.Join(dir, "hooks", manifestName)); err != nil {
				t.Errorf("no manifest for the guard: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "settings.json")); !os.IsNotExist(err) {
				t.Errorf("a managed install wrote settings.json: %v", err)
			}
			// The guard is installed once: one write of it, not a second from a hooks step.
			guardActions := 0
			for _, a := range res.Actions {
				if a.Path == guard && a.Action != ActionSkip {
					guardActions++
				}
			}
			if guardActions != 1 {
				t.Errorf("%d install actions for the guard, want 1: %v", guardActions, actionsOf(res))
			}
			joined := strings.Join(res.Warnings, "\n")
			if !hooks {
				if len(res.Warnings) != 0 {
					t.Errorf("a managed install without --hooks printed %v", res.Warnings)
				}
				if !hasNotAction(res, ActionSkip) {
					t.Errorf("a managed install without --hooks recorded a snippet: %v", actionsOf(res))
				}
			} else {
				if !strings.Contains(joined, "managed-settings") {
					t.Errorf("the snippet does not name the managed settings: %v", res.Warnings)
				}
				snippet := joined
				if !strings.Contains(snippet, `"command":"`+shellQuote(guard)+`"`) {
					t.Errorf("the snippet names no guard: %v", res.Warnings)
				}
				if !hasAction(res, ActionSkip, guard) {
					t.Errorf("the snippet is not an action: %v", actionsOf(res))
				}
			}
			// Nothing went to the home directory.
			if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
				t.Errorf("a managed install wrote below HOME: %v", err)
			}
		})
	}
}

// A managed install always holds the guard: uninstall removes it and its manifest without --hooks, and
// a dry run of it has exactly one action for the guard.
func TestInstallManagedGuardUninstall(t *testing.T) {
	o, _, _ := testOpts(t)
	dir := t.TempDir()
	o.Scope, o.ManagedDir = ScopeManaged, dir
	o.Hooks, o.DryRun = true, true
	// A fresh directory: the plan has one write for the guard.
	res, err := Install(o)
	if err != nil {
		t.Fatal(err)
	}
	guard := filepath.Join(dir, "hooks", guardName)
	n := 0
	for _, a := range res.Actions {
		if a.Path == guard && a.Action != ActionSkip {
			n++
		}
	}
	if n != 1 || !hasAction(res, ActionWrite, guard) {
		t.Errorf("%d install actions for the guard, want one write: %v", n, actionsOf(res))
	}
	o.DryRun, o.Hooks = false, false
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(guard); err != nil {
		t.Fatalf("no guard after a managed install without --hooks: %v", err)
	}
	if _, err := Uninstall(o); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{guard, filepath.Join(dir, "hooks", manifestName)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived the uninstall: %v", p, err)
		}
	}
}

func TestInstallValidate(t *testing.T) {
	o, _, _ := testOpts(t)
	o.Scope, o.MCP = ScopeManaged, true
	o.ManagedDir = t.TempDir()
	if _, err := Install(o); err == nil || !strings.Contains(err.Error(), "--mcp") {
		t.Errorf("--managed --mcp: %v", err)
	}
	o, _, _ = testOpts(t)
	o.AgentsMD = true
	o.Scope = ScopeUser
	if _, err := Install(o); err == nil || !strings.Contains(err.Error(), "--agents-md") {
		t.Errorf("--agents-md in user scope: %v", err)
	}
	if _, err := ResolveAgents([]string{"claude", "nope"}); err == nil {
		t.Error("an unknown agent was accepted")
	}
	got, err := ResolveAgents([]string{"claude,codex", "claude"})
	if err != nil || len(got) != 2 {
		t.Errorf("ResolveAgents: %v %v", got, err)
	}
	if got, err := ResolveAgents(nil); err != nil || len(got) != 3 {
		t.Errorf("ResolveAgents(all): %v %v", got, err)
	}
}

// Uninstall removes exactly what the kit wrote; a file the user changed is kept.
func TestUninstall(t *testing.T) {
	o, home, _ := testOpts(t)
	o.MCP, o.Hooks = true, true
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(home, ".claude", "skills", "teknoir-platform", "SKILL.md")
	if err := os.WriteFile(skill, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o.MCP, o.Hooks = true, true
	res, err := Uninstall(o)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, skill); got != "mine\n" {
		t.Errorf("the changed file was deleted: %q", got)
	}
	for _, p := range []string{
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".claude", "hooks", guardName),
		filepath.Join(home, ".claude", "hooks", manifestName),
		filepath.Join(home, ".agents", "skills", manifestName),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", p, err)
		}
	}
	if !hasAction(res, ActionKeep, skill) {
		t.Errorf("actions %v", actionsOf(res))
	}
	// The MCP entries are gone and the settings entry with them.
	if got := readFile(t, filepath.Join(home, ".claude.json")); strings.Contains(got, "teknoir") {
		t.Errorf(".claude.json still names teknoir: %s", got)
	}
	if got := readFile(t, filepath.Join(home, ".claude", "settings.json")); strings.Contains(got, guardName) {
		t.Errorf("settings.json still has the guard: %s", got)
	}
}

// taggedKit is a kit of one skill whose SKILL.md carries an audience block, for the rendering tests.
func taggedKit() fstest.MapFS {
	return fstest.MapFS{
		"skills/teknoir-platform/SKILL.md": &fstest.MapFile{Data: []byte(
			"---\nname: teknoir-platform\ndescription: d\n---\nhead\n" +
				"<!-- for: person -->\nfor a person\n<!-- /for -->\n" +
				"<!-- for: bot -->\nfor a bot\n<!-- /for -->\n" +
				"tail\n")},
		"skills/teknoir-platform/scripts/run": &fstest.MapFile{Data: []byte("#!/bin/sh\n")},
		"AGENTS.snippet.md":                   &fstest.MapFile{Data: []byte("snippet\n<!-- for: bot -->\nbot line\n<!-- /for -->\n")},
	}
}

// TestInstallRendersAudience: an install renders every .md file for the audience, and the manifest
// records the rendered bytes, so list with the same audience is in sync and with another is changed.
func TestInstallRendersAudience(t *testing.T) {
	o, home, _ := testOpts(t)
	o.FS = taggedKit()
	o.Agents = []Agent{AgentClaude}
	o.Audience = "bot-read"
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(home, ".claude", "skills", skillRel))
	if err != nil {
		t.Fatal(err)
	}
	want := "---\nname: teknoir-platform\ndescription: d\n---\nhead\nfor a bot\ntail\n"
	if string(got) != want {
		t.Errorf("the installed SKILL.md = %q, want %q", got, want)
	}
	// A non-.md file is copied as it is.
	script, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "teknoir-platform", "scripts", "run"))
	if err != nil {
		t.Fatal(err)
	}
	if string(script) != "#!/bin/sh\n" {
		t.Errorf("the script = %q", script)
	}
	res, err := List(o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.InSync() {
		t.Errorf("a bot-read install is not in sync with bot-read: %+v", res.Roots)
	}
	o.Audience = "person"
	res, err = List(o)
	if err != nil {
		t.Fatal(err)
	}
	// The installed file still matches its manifest, so it is not changed; what differs is the kit as
	// the person's view renders it, so the file is outdated and the root is not in sync.
	if res.InSync() || !slices.Contains(res.Roots[0].Outdated, skillRel) {
		t.Errorf("the person's list does not report the install as outdated: %+v", res.Roots)
	}
}

// TestInstallRawKeepsTags: the raw audience installs the kit's bytes as they are.
func TestInstallRawKeepsTags(t *testing.T) {
	o, home, _ := testOpts(t)
	o.FS = taggedKit()
	o.Agents = []Agent{AgentClaude}
	o.Audience = "raw"
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(home, ".claude", "skills", skillRel))
	if err != nil {
		t.Fatal(err)
	}
	src, _ := fs.ReadFile(taggedKit(), "skills/teknoir-platform/SKILL.md")
	if string(got) != string(src) {
		t.Errorf("the raw install differs from the kit:\n%s", got)
	}
	res, err := List(o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.InSync() {
		t.Errorf("a raw install is not in sync with raw: %+v", res.Roots)
	}
}

// TestInstallAgentsMDSnippetRendered: the AGENTS.md snippet is rendered for the audience too.
func TestInstallAgentsMDSnippetRendered(t *testing.T) {
	o, _, project := testOpts(t)
	o.FS = taggedKit()
	o.Agents = []Agent{AgentClaude}
	o.Scope = ScopeProject
	o.AgentsMD = true
	o.Audience = "bot-creator"
	if _, err := Install(o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(project, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "bot line") || strings.Contains(string(data), "<!-- for:") {
		t.Errorf("the snippet is not rendered for the audience:\n%s", data)
	}
}

// TestInstallUnknownAudience: an audience that is not one of the six is refused before anything runs.
func TestInstallUnknownAudience(t *testing.T) {
	o, _, _ := testOpts(t)
	o.Audience = "bot"
	_, err := Install(o)
	if err == nil || !strings.Contains(err.Error(), "unknown audience") || !strings.Contains(err.Error(), "bot-read") {
		t.Fatalf("Install with an unknown audience: %v", err)
	}
}

// TestInstallBrokenTags: a guide with broken audience tags fails the install, naming the file.
func TestInstallBrokenTags(t *testing.T) {
	o, _, _ := testOpts(t)
	o.FS = fstest.MapFS{
		"skills/teknoir-platform/SKILL.md": &fstest.MapFile{Data: []byte("---\ndescription: d\n---\n<!-- for: bot -->\n")},
	}
	o.Agents = []Agent{AgentClaude}
	o.Audience = "bot-read"
	if _, err := Install(o); err == nil || !strings.Contains(err.Error(), "SKILL.md") {
		t.Fatalf("Install over broken tags: %v", err)
	}
}
