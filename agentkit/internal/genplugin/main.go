// Command genplugin writes plugin/teknoir, the Claude Code plugin the marketplace serves, from the
// embedded kit. Run it from the repository root after changing any kit file:
//
//	go run ./agentkit/internal/genplugin
//
// It renders every markdown file for the person view, copies the rest, and deletes files that the kit
// no longer has.
package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	kit "github.com/teknoir/cli/agentkit"
	"github.com/teknoir/cli/agentkit/internal/plugin"
)

// outDir is the plugin root the marketplace serves.
const outDir = "plugin/teknoir"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "genplugin:", err)
		os.Exit(1)
	}
}

// run builds the tree in memory, removes every file the kit no longer has, and writes the rest.
func run() error {
	files, err := plugin.Build(kit.FS)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	if err := removeStale(files); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := files[name]
		p := filepath.Join(outDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, f.Data, f.Mode); err != nil {
			return err
		}
		if err := os.Chmod(p, f.Mode); err != nil {
			return err
		}
	}
	return nil
}

// removeStale deletes every file under outDir that the build does not produce, then the directories
// that become empty.
func removeStale(files map[string]plugin.File) error {
	var dirs []string
	err := filepath.WalkDir(outDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != outDir {
				dirs = append(dirs, p)
			}
			return nil
		}
		rel, err := filepath.Rel(outDir, p)
		if err != nil {
			return err
		}
		if _, ok := files[filepath.ToSlash(rel)]; !ok {
			return os.Remove(p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// WalkDir visits a directory before its children, so the reverse removes the deepest first; one
	// that still holds a generated file stays (ENOTEMPTY).
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) && !os.IsExist(err) {
			return err
		}
	}
	return nil
}
