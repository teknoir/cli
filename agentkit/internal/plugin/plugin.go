// Package plugin builds the Claude Code plugin tree from the embedded kit. The marketplace points its
// teknoir plugin at plugin/teknoir, so the tree must hold the kit rendered for the person: a plugin
// install cannot run the renderer, and the raw kit would show every audience's blocks at once.
package plugin

import (
	"fmt"
	"io/fs"
	"strings"

	render "github.com/teknoir/cli/pkg/agentkit"
)

// File is one file of the plugin tree.
type File struct {
	Data []byte
	Mode fs.FileMode
}

// Build returns the plugin's files, keyed by their slash path relative to the plugin root: the plugin
// manifest, the MCP registration, the guard hook and the skills. Every markdown file is rendered for
// the person view; every other file is copied byte for byte. A file gets the mode `tnctl agent
// install` gives it: 0755 below hooks/ or scripts/ and for a script with a shebang, 0644 otherwise.
func Build(fsys fs.FS) (map[string]File, error) {
	out := make(map[string]File)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !wanted(p) {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".md") {
			data, err = render.Render(data, render.View{Person: true})
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		out[p] = File{Data: data, Mode: modeFor(p, data)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// wanted reports whether a source path belongs in the plugin: the manifest, the MCP registration,
// the hook and the skills. AGENTS.snippet.md and the kit's README are not plugin files.
func wanted(p string) bool {
	return p == ".mcp.json" ||
		strings.HasPrefix(p, ".claude-plugin/") ||
		strings.HasPrefix(p, "hooks/") ||
		strings.HasPrefix(p, "skills/")
}

// modeFor is the mode `tnctl agent install` writes a file with, so the plugin and an install agree:
// executable below hooks/ or scripts/ and for a script with a shebang, 0644 otherwise.
func modeFor(p string, data []byte) fs.FileMode {
	switch {
	case strings.HasPrefix(p, "hooks/"), strings.Contains(p, "/scripts/"):
		return 0o755
	case strings.HasPrefix(string(data), "#!"):
		return 0o755
	}
	return 0o644
}
