package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/sshsign"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
)

// ansible and ansible-playbook in bot mode: one device check per run, one inventory of the devices
// the run lists, and a signing agent the platform answers. The argv rules, the listing phase, the
// inventory file and the act report are in stage3b-contracts.md 1.3 and 8.

const (
	// envAnsibleInventoryFile names the run's inventory file for the `tnctl ansible-inventory` shim.
	envAnsibleInventoryFile = "TNCTL_ANSIBLE_INVENTORY_FILE"
	// ansibleCheckSeconds is the check's time for an ansible run (contract 1.3).
	ansibleCheckSeconds = 600
)

var (
	// ansibleRunCap bounds one bot ansible run.
	ansibleRunCap = 10 * time.Minute
	// ansibleListTimeout bounds the --list-hosts run that produces the check's devices.
	ansibleListTimeout = 2 * time.Minute
	// ansibleControlTimeout bounds the ssh -O exit of one host at the end of a run.
	ansibleControlTimeout = 5 * time.Second
)

// runBotAnsible runs ansible or ansible-playbook for a TeknoirBot: the argv rules first, then the
// listing phase over the namespace's devices, one device check, then the run with a grant.
func runBotAnsible(cmd *cobra.Command, tool string, args []string, botNS string) error {
	// 1. The argv rules come before anything else: an argv that names its own connection, user,
	// keys or inventory is refused before the listing phase and before the check.
	if err := checkBotAnsibleArgv(args); err != nil {
		return err
	}
	if cmd.Root().PersistentFlags().Changed("domain") || cmd.Root().PersistentFlags().Changed("config") {
		return usageErr("bot mode uses $TEKNOIRBOT_API; --domain and --config are not used")
	}
	if err := checkBotNamespace(botNS); err != nil {
		return err
	}
	if err := deviceOutsideTurn(); err != nil {
		return err
	}
	// A signal to tnctl ends the context, so every deferred cleanup (the tool, the agent, the
	// masters, the run's directory) still runs.
	ctx, stop := signalContext(cmd.Context())
	defer stop()
	sweepBotTmpDirs()
	bin, err := exec.LookPath(tool)
	if err != nil {
		return fmt.Errorf("%s is not installed or not in PATH (install Ansible, e.g. 'pipx install ansible-core')", tool)
	}
	fl, domain, ns, err := defaultEnv.targetClient()
	if err != nil {
		return err
	}

	// The main playbook is read once: its sha goes in the check, and its become lines make the run
	// root (contract 1.3).
	var playbook string
	var playbookData []byte
	if tool == "ansible-playbook" {
		playbook = ansibleMainPlaybook(args)
		if playbook == "" {
			return usageErr("ansible-playbook needs a playbook")
		}
		playbookData, err = os.ReadFile(playbook)
		if err != nil {
			return newErr(codeError, "cannot read the playbook %s: %s", playbook, oneLine(err.Error()))
		}
	}
	root := botAnsibleRoot(args, playbookData)

	// The per-run directory holds the listing inventory, the run's inventory, the public keys,
	// known_hosts, the agent socket and the masters' sockets; it is removed at exit.
	dir, err := os.MkdirTemp("", "tnctl-ansible-*")
	if err != nil {
		return newErr(codeError, "cannot create the run's temporary directory: %s", oneLine(err.Error()))
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := writeBotAnsibleConfig(dir); err != nil {
		return err
	}

	hosts, err := botAnsibleListHosts(ctx, fl, bin, dir, args, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		return newErr(codeNotFound, "no device matches")
	}

	req := newDeviceCheckRequest(tool, hosts, root, shJoin(args), ansibleCheckSeconds)
	if tool == "ansible-playbook" {
		req.PlaybookPath = playbook
		sum := sha256.Sum256(playbookData)
		req.PlaybookSha256 = hex.EncodeToString(sum[:])
	}
	tail := &tailWriter{}
	out := io.MultiWriter(cmd.OutOrStdout(), tail)
	errOut := io.MultiWriter(cmd.ErrOrStderr(), tail)
	// The run's directory stays live while the person decides: every approval poll moves its mtime,
	// so the stale sweep never removes a run that is waiting.
	fl.OnApprovalPoll = botAnsiblePollHook(dir)
	defer func() { fl.OnApprovalPoll = nil }()
	return runDeviceChecked(ctx, fl, req, func(grant string) error {
		return botAnsibleRun(ctx, botAnsibleRunInput{
			fleet: fl, grant: grant, tool: tool, bin: bin, dir: dir,
			domain: domain, ns: ns, hosts: hosts, root: root, args: args,
			stdin: cmd.InOrStdin(), stdout: out, stderr: errOut,
		})
	}, tail)
}

// botAnsiblePollHook is the confirm loop's poll hook of an ansible run: it moves the run
// directory's mtime, so the stale sweep (botTmpMaxAge) never removes a run that is waiting for the
// person's OK.
func botAnsiblePollHook(dir string) func() {
	return func() {
		now := time.Now()
		_ = os.Chtimes(dir, now, now)
	}
}

// botAnsibleListHosts is the listing phase: every device of the bot's namespace goes into
// hosts.json, and <tool> --list-hosts says which ones the argv selects. It runs before any grant
// exists, with the grant and the act report taken out of its environment.
func botAnsibleListHosts(ctx context.Context, fl *api.Fleet, bin, dir string, args []string, stderr io.Writer) ([]string, error) {
	deviceList, err := fl.Devices(ctx, nil)
	if err != nil {
		return nil, classify(err)
	}
	hosts := map[string]any{}
	for _, d := range deviceList {
		// A bot's own computer is never a target, so no argv can select it with hosts: all.
		if d.Name != "" && !strings.HasPrefix(d.Name, botComputerPrefix) {
			hosts[d.Name] = map[string]any{}
		}
	}
	body, err := json.Marshal(map[string]any{"all": map[string]any{"hosts": hosts}})
	if err != nil {
		return nil, newErr(codeError, "cannot build the listing inventory: %s", oneLine(err.Error()))
	}
	hostsPath := filepath.Join(dir, "hosts.json")
	if err := os.WriteFile(hostsPath, body, 0o600); err != nil {
		return nil, newErr(codeError, "cannot write the listing inventory: %s", oneLine(err.Error()))
	}
	lctx, cancel := context.WithTimeout(ctx, ansibleListTimeout)
	defer cancel()
	c := exec.CommandContext(lctx, bin, append([]string{"-i", hostsPath, "--list-hosts"}, args...)...)
	c.Env = botAnsibleEnv("", botAnsibleConfigPath(dir))
	var buf bytes.Buffer
	c.Stdout, c.Stderr = &buf, &buf
	err = c.Run()
	listed := parseListHosts(buf.String())
	if buf.Len() > 0 {
		_, _ = io.Copy(stderr, &buf)
	}
	if err == nil {
		return listed, nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return nil, newErr(codeError, "cannot run %s --list-hosts: %s", filepath.Base(bin), oneLine(err.Error()))
	}
	switch {
	case lctx.Err() == context.DeadlineExceeded && ctx.Err() == nil:
		// The listing has its own time limit, shorter than the run's.
		return nil, timedOut(ansibleListTimeout)
	case ctx.Err() != nil:
		// tnctl itself was stopped: the listing's own status is not the answer.
		return nil, interrupted()
	case ee.ExitCode() < 0:
		return nil, newErr(codeError, "%s --list-hosts was stopped by a signal", filepath.Base(bin))
	}
	return nil, botAnsibleExitCode(ee.ExitCode())
}

// listHostsBlock matches the "hosts (N):" line of ansible's --list-hosts output, capturing its
// indentation: the host names are the more-indented lines after it.
var listHostsBlock = regexp.MustCompile(`^([ \t]*)hosts \(\d+\):\s*$`)

// parseListHosts reads the host names of every play of a --list-hosts answer, deduped and in order.
func parseListHosts(out string) []string {
	var hosts []string
	seen := map[string]bool{}
	blockIndent := -1
	for _, line := range strings.Split(out, "\n") {
		if m := listHostsBlock.FindStringSubmatch(line); m != nil {
			blockIndent = len(m[1])
			continue
		}
		if blockIndent < 0 {
			continue
		}
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent <= blockIndent {
			blockIndent = -1
			continue
		}
		if strings.HasPrefix(name, "[") || !nameRE.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		hosts = append(hosts, name)
	}
	return hosts
}

// becomePlaybookLine is a playbook's own become: yes (contract 1.3).
var becomePlaybookLine = regexp.MustCompile(`(?m)^\s*-?\s*become:\s*(true|yes|True|Yes)\b`)

// botAnsibleRoot reports whether the run becomes root: the argv asks for it, or the main playbook
// does.
func botAnsibleRoot(args []string, playbook []byte) bool {
	root := false
	_, _ = walkAnsibleArgs(args, func(name, _ string, short bool) error {
		switch name {
		case "become", "become-user", "ask-become-pass", "become-password-file":
			root = true
		}
		return nil
	})
	return root || (playbook != nil && becomePlaybookLine.Match(playbook))
}

// ansibleMainPlaybook is the first non-flag argument of an ansible-playbook argv, or "".
func ansibleMainPlaybook(args []string) string {
	pos, _ := walkAnsibleArgs(args, func(string, string, bool) error { return nil })
	if len(pos) == 0 {
		return ""
	}
	return pos[0]
}

// botComputerPrefix is the name prefix of a TeknoirBot's own computer. A bot computer is never a
// device target (contract 1.3), so the listing inventory leaves it out.
const botComputerPrefix = "tb-"

// ansibleLongOpts is ansible's and ansible-playbook's whole long option list, every spelling and
// alias, mapped to its canonical name (ansible-core 2.18.20 and 2.21.5; an option only one version
// has is in it too). It is an exact allowlist, not a prefix match: ansible's argparse accepts any
// unique prefix (--priv is --private-key), so a bot refuses everything a prefix could stand for.
var ansibleLongOpts = map[string]string{
	"help":                     "help",
	"version":                  "version",
	"verbose":                  "verbose",
	"become":                   "become",
	"become-method":            "become-method",
	"become-user":              "become-user",
	"ask-become-pass":          "ask-become-pass",
	"become-password-file":     "become-password-file",
	"become-pass-file":         "become-password-file",
	"inventory":                "inventory",
	"inventory-file":           "inventory",
	"list-hosts":               "list-hosts",
	"limit":                    "limit",
	"flush-cache":              "flush-cache",
	"poll":                     "poll",
	"background":               "background",
	"one-line":                 "one-line",
	"tree":                     "tree",
	"private-key":              "private-key",
	"key-file":                 "private-key",
	"user":                     "user",
	"connection":               "connection",
	"timeout":                  "timeout",
	"ssh-common-args":          "ssh-common-args",
	"sftp-extra-args":          "sftp-extra-args",
	"scp-extra-args":           "scp-extra-args",
	"ssh-extra-args":           "ssh-extra-args",
	"ask-pass":                 "ask-pass",
	"connection-password-file": "connection-password-file",
	"conn-pass-file":           "connection-password-file",
	"check":                    "check",
	"diff":                     "diff",
	"extra-vars":               "extra-vars",
	"vault-id":                 "vault-id",
	"ask-vault-password":       "ask-vault-password",
	"ask-vault-pass":           "ask-vault-password",
	"vault-password-file":      "vault-password-file",
	"vault-pass-file":          "vault-password-file",
	"forks":                    "forks",
	"module-path":              "module-path",
	"playbook-dir":             "playbook-dir",
	"task-timeout":             "task-timeout",
	"args":                     "args",
	"module-name":              "module-name",
	"force-handlers":           "force-handlers",
	"tags":                     "tags",
	"skip-tags":                "skip-tags",
	"syntax-check":             "syntax-check",
	"list-tasks":               "list-tasks",
	"list-tags":                "list-tags",
	"step":                     "step",
	"start-at-task":            "start-at-task",
}

// ansibleLongValue are the canonical long options that take a value.
var ansibleLongValue = map[string]bool{
	"become-method": true, "become-user": true, "become-password-file": true,
	"inventory": true, "limit": true, "poll": true, "background": true, "tree": true,
	"private-key": true, "user": true, "connection": true, "timeout": true,
	"ssh-common-args": true, "sftp-extra-args": true, "scp-extra-args": true,
	"ssh-extra-args": true, "connection-password-file": true, "extra-vars": true,
	"vault-id": true, "vault-password-file": true, "forks": true, "module-path": true,
	"playbook-dir": true, "task-timeout": true, "args": true, "module-name": true,
	"tags": true, "skip-tags": true, "start-at-task": true,
}

// ansibleShortOpts are ansible's and ansible-playbook's short options, each mapped to its long
// canonical name. Two spellings share a letter (-t is --tree for ansible and --tags for
// ansible-playbook); both take a value and neither is refused, so one entry serves both.
var ansibleShortOpts = map[byte]string{
	'h': "help", 'v': "verbose", 'b': "become", 'K': "ask-become-pass",
	'i': "inventory", 'l': "limit", 'P': "poll", 'B': "background", 'o': "one-line",
	't': "tags", 'u': "user", 'c': "connection", 'T': "timeout", 'k': "ask-pass",
	'C': "check", 'D': "diff", 'e': "extra-vars", 'J': "ask-vault-password",
	'f': "forks", 'M': "module-path", 'a': "args", 'm': "module-name",
}

// walkAnsibleArgs visits every flag of an ansible argv, in every spelling (--name=value, --name
// value, -x, -xvalue, -e=value, clusters of short flags), and returns the positional arguments in
// order. A long option is visited under its canonical name; a spelling ansible's parser would
// accept but this table does not know (a prefix, or an unknown option) is a usage error, and so is
// a short flag it does not know. The value of a flag is never visited, so "-a 'echo -i'" is one
// value, not an -i.
func walkAnsibleArgs(args []string, visit func(name, value string, short bool) error) ([]string, error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(pos, args[i+1:]...), nil
		case strings.HasPrefix(a, "--"):
			name, val, hasVal := strings.Cut(a[2:], "=")
			canonical, ok := ansibleLongOpts[name]
			if !ok {
				return nil, usageErr("use the full option name: --%s is not one tnctl knows", name)
			}
			if !hasVal && ansibleLongValue[canonical] && i+1 < len(args) {
				val = args[i+1]
				i++
			}
			if err := visit(canonical, val, false); err != nil {
				return nil, err
			}
		case len(a) > 1 && a[0] == '-':
			cluster := a[1:]
			for j := 0; j < len(cluster); j++ {
				canonical, ok := ansibleShortOpts[cluster[j]]
				if !ok {
					return nil, usageErr("-%c is not an option tnctl knows for a TeknoirBot", cluster[j])
				}
				if !ansibleLongValue[canonical] {
					if err := visit(canonical, "", true); err != nil {
						return nil, err
					}
					continue
				}
				// A value-taking flag's value is the rest of the cluster or the next argument. An
				// attached value's one leading "=" is dropped, as argparse does: -e=x and -e x are
				// the same, and so is -ve=x.
				var val string
				if j+1 < len(cluster) {
					val = strings.TrimPrefix(cluster[j+1:], "=")
				} else if i+1 < len(args) {
					val = args[i+1]
					i++
				}
				if err := visit(canonical, val, true); err != nil {
					return nil, err
				}
				break
			}
		default:
			pos = append(pos, a)
		}
	}
	return pos, nil
}

// botAnsibleRefused are the canonical flags a bot's ansible argv may not carry, mapped to the
// spelling in the refusal: they would replace the device login, the connection, the transport or
// the playbook directory the platform gives it (contract 1.3).
var botAnsibleRefused = map[string]string{
	"inventory":                "--inventory",
	"connection":               "--connection",
	"user":                     "--user",
	"private-key":              "--private-key",
	"ssh-common-args":          "--ssh-common-args",
	"ssh-extra-args":           "--ssh-extra-args",
	"scp-extra-args":           "--scp-extra-args",
	"sftp-extra-args":          "--sftp-extra-args",
	"become-method":            "--become-method",
	"module-path":              "--module-path",
	"playbook-dir":             "--playbook-dir",
	"connection-password-file": "--connection-password-file",
	"ask-pass":                 "--ask-pass",
}

// checkBotAnsibleArgv refuses the flags a bot's ansible argv may not carry, and every option
// ansible's parser would accept but this tnctl does not know, before anything runs.
func checkBotAnsibleArgv(args []string) error {
	_, err := walkAnsibleArgs(args, func(name, value string, short bool) error {
		if canonical, ok := botAnsibleRefused[name]; ok {
			return usageErr("%s is not allowed for a TeknoirBot: the platform gives each device's login, connection and inventory", canonical)
		}
		if name == "extra-vars" {
			return checkBotExtraVars(value)
		}
		return nil
	})
	return err
}

// ansibleExtraVarFileMax caps an @file extra-vars file.
const ansibleExtraVarFileMax = 1 << 20

// botAnsibleVarAssignment matches an ansible_* variable being assigned anywhere in an extra-vars
// value, in any spelling ("ansible_user=root", "ansible_user: root", "ansible_user =root"). It is
// defence in depth behind the structural checks: a spelling they do not read is still refused.
var botAnsibleVarAssignment = regexp.MustCompile(`ansible_[A-Za-z0-9_]*\s*[=:]`)

// botExtraVarRefusal is the refusal of an extra var that sets an ansible_* variable.
func botExtraVarRefusal(name string) error {
	return usageErr("--extra-vars may not set %s for a TeknoirBot: the platform gives each device's login, connection and inventory", name)
}

// checkBotExtraVars refuses an extra var that sets an ansible_* variable, which would replace the
// device login or the transport the platform gives it. ansible's own reading of -e is mirrored: a
// value starting with @ is a file, one starting with [ or { is JSON or YAML, and anything else is
// shell-like k=v words; every form is refused when a top-level name starts ansible_.
func checkBotExtraVars(value string) error {
	if botAnsibleVarAssignment.MatchString(value) {
		return usageErr("--extra-vars may not set an ansible_* variable for a TeknoirBot: the platform gives each device's login, connection and inventory")
	}
	switch t := strings.TrimSpace(value); {
	case strings.HasPrefix(value, "@"):
		return checkBotExtraVarsFile(value)
	case strings.HasPrefix(t, "["), strings.HasPrefix(t, "{"):
		m, ok := botExtraVarsMap([]byte(t))
		if !ok {
			return usageErr("--extra-vars %s: inline variables must be a map", value)
		}
		return refusedAnsibleVars(m, botExtraVarRefusal)
	}
	return checkBotExtraVarsWords(value)
}

// checkBotExtraVarsFile is the @file form: the file must be a regular file a person can read, and
// parse as a map.
func checkBotExtraVarsFile(value string) error {
	path := strings.TrimPrefix(value, "@")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return usageErr("--extra-vars %s: cannot read the file", value)
	}
	if fi.Size() > ansibleExtraVarFileMax {
		return usageErr("--extra-vars %s: the file is too large", value)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return usageErr("--extra-vars %s: cannot read the file", value)
	}
	m, ok := botExtraVarsMap(b)
	if !ok {
		return usageErr("--extra-vars %s: the file is not a map of variables", value)
	}
	return refusedAnsibleVars(m, botExtraVarRefusal)
}

// botExtraVarsMap parses JSON or YAML into a map, as ansible's loader does: JSON first (a duplicate
// key keeps the last value), then YAML. ok is false for anything that is not a map, a top-level
// list included.
func botExtraVarsMap(b []byte) (map[string]any, bool) {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err == nil && m != nil {
		return m, true
	}
	var v any
	if err := yaml.Unmarshal(b, &v); err != nil {
		return nil, false
	}
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	return m, true
}

// checkBotExtraVarsWords is the k=v form: ansible's parse_kv splits the value like a shell does
// (whitespace separates words; quotes and backslashes group), and every word's name is checked.
func checkBotExtraVarsWords(value string) error {
	for _, word := range ansibleSplitArgs(value) {
		name, _, ok := strings.Cut(word, "=")
		if !ok {
			continue
		}
		if name = strings.TrimSpace(name); strings.HasPrefix(name, "ansible_") {
			return botExtraVarRefusal(name)
		}
	}
	return nil
}

// ansibleSplitArgs splits value into words as Python's shlex, and so ansible's parse_kv, does:
// whitespace separates words outside quotes; single quotes are literal; inside double quotes and
// in unquoted text a backslash escapes the next character.
func ansibleSplitArgs(value string) []string {
	var words []string
	var b strings.Builder
	inWord := false
	var quote byte
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		case quote == '"':
			switch {
			case c == '"':
				quote = 0
			case c == '\\' && i+1 < len(value):
				i++
				b.WriteByte(value[i])
			default:
				b.WriteByte(c)
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				words = append(words, b.String())
				b.Reset()
				inWord = false
			}
		case c == '\'' || c == '"':
			quote = c
			inWord = true
		case c == '\\' && i+1 < len(value):
			i++
			b.WriteByte(value[i])
			inWord = true
		default:
			b.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, b.String())
	}
	return words
}

// refusedAnsibleVars refuses an extra-vars map with a top-level ansible_* key.
func refusedAnsibleVars(m map[string]any, refuse func(string) error) error {
	for k := range m {
		if strings.HasPrefix(k, "ansible_") {
			return refuse(k)
		}
	}
	return nil
}

// botAnsibleInherited are the only ANSIBLE_* variables a bot's ansible run inherits: where to run
// and how to print, never which key, config, plugin or connection to use.
var botAnsibleInherited = map[string]bool{
	"ANSIBLE_HOME": true, "ANSIBLE_LOCAL_TEMP": true, "ANSIBLE_HOST_KEY_CHECKING": true,
	"ANSIBLE_RETRY_FILES_ENABLED": true, "ANSIBLE_FORCE_COLOR": true, "ANSIBLE_NOCOLOR": true,
}

// botAnsibleEnv is the environment of a child of an ansible run (the listing, the run itself, the
// masters' cleanup): the grant and the act report are taken out, the user's ssh agent never reaches
// the devices, every inherited ANSIBLE_* variable is dropped except botAnsibleInherited, and
// cfgPath, when set, is the run's own ANSIBLE_CONFIG.
func botAnsibleEnv(grant, cfgPath string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == envBotDeviceGrant || k == envActReport || k == "SSH_AUTH_SOCK":
			continue
		case strings.HasPrefix(k, "ANSIBLE_") && !botAnsibleInherited[k]:
			continue
		}
		env = append(env, kv)
	}
	if grant != "" {
		env = append(env, envBotDeviceGrant+"="+grant)
	}
	if cfgPath != "" {
		env = append(env, "ANSIBLE_CONFIG="+cfgPath)
	}
	return env
}

// botAnsibleConfigPath is the run's ansible.cfg, inside the run's directory.
func botAnsibleConfigPath(dir string) string { return filepath.Join(dir, "ansible.cfg") }

// writeBotAnsibleConfig pins ansible's configuration for a run (contract 1.3): ANSIBLE_CONFIG
// points at this file, and its only section is [defaults], so neither ./ansible.cfg nor
// ~/.ansible.cfg is read and nothing in them can change the connection.
func writeBotAnsibleConfig(dir string) error {
	path := botAnsibleConfigPath(dir)
	if err := writeFileIfDifferent(path, []byte("[defaults]\n"), 0o600); err != nil {
		return newErr(codeError, "cannot write the run's ansible.cfg: %s", oneLine(err.Error()))
	}
	return nil
}

// botAnsibleRunInput is one run with a grant.
type botAnsibleRunInput struct {
	fleet  *api.Fleet
	grant  string
	tool   string
	bin    string
	dir    string
	domain string
	ns     string
	hosts  []string
	root   bool
	args   []string

	stdin          io.Reader
	stdout, stderr io.Writer
}

// botAnsibleLogin is one device's login as the run needs it.
type botAnsibleLogin struct {
	Name      string
	Username  string
	Password  string
	PublicKey string
}

// botAnsibleRun runs the tool with the grant: the logins, the inventory and the signing agent are
// prepared first, and the tool's masters and the agent are stopped whatever ends the run.
func botAnsibleRun(ctx context.Context, in botAnsibleRunInput) error {
	logins, err := botAnsibleLogins(ctx, in)
	if err != nil {
		return err
	}
	stopAgent, err := startBotAnsibleAgent(ctx, in.fleet, in.grant, in.dir, logins)
	if err != nil {
		return err
	}
	defer stopAgent()
	invPath, err := writeBotAnsibleInventory(in, logins)
	if err != nil {
		return err
	}
	shim, err := writeBotAnsibleShim(in.dir)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, ansibleRunCap)
	defer cancel()
	c := exec.CommandContext(runCtx, in.bin, append([]string{"-i", shim}, in.args...)...)
	c.Env = append(botAnsibleEnv(in.grant, botAnsibleConfigPath(in.dir)), envAnsibleInventoryFile+"="+invPath)
	c.Stdin, c.Stdout, c.Stderr = in.stdin, in.stdout, in.stderr
	runErr := runForwarding(c, nil)
	// The devices' become passwords are not needed once the tool is gone: drop them before the
	// masters are closed, so nothing that runs after the tool can read them.
	clearBotAnsiblePasswords(in, logins)
	closeBotAnsibleMasters(in.dir, logins)
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return timedOut(ansibleRunCap)
	}
	if ctx.Err() != nil {
		// tnctl itself was stopped: a signal reached the tool, and its own status is not the answer.
		return interrupted()
	}
	if runErr == nil {
		return nil
	}
	var ee *exec.ExitError
	if !errors.As(runErr, &ee) {
		return newErr(codeError, "cannot run %s: %s", in.tool, oneLine(runErr.Error()))
	}
	return botAnsibleExit(ee.ExitCode(), in)
}

// botAnsibleLogins asks for every listed host's login with the grant, before anything runs. A host
// without a usable login ends the run at exit 3.
func botAnsibleLogins(ctx context.Context, in botAnsibleRunInput) ([]botAnsibleLogin, error) {
	res, _, err := in.fleet.BotLogin(ctx, in.grant, in.hosts)
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Status == 409 {
			return nil, newErr(codeNotFound, "the platform has no usable device login yet: %s", deviceMessage(ae, "the device's key pair is still being created"))
		}
		return nil, deviceGrantError(err, in.ns, in.hosts[0])
	}
	byName := map[string]api.BotDeviceLogin{}
	for _, d := range res.Devices {
		byName[d.Name] = d
	}
	notReady := map[string]bool{}
	for _, n := range res.NotReady {
		notReady[n] = true
	}
	var bad []string
	var logins []botAnsibleLogin
	for _, h := range in.hosts {
		d, ok := byName[h]
		if !ok || notReady[h] {
			bad = append(bad, h)
			continue
		}
		if err := validLoginName(d.Username); err != nil {
			return nil, newErr(codeError, "the platform's login for device %s is not usable: %s", h, oneLine(err.Error()))
		}
		logins = append(logins, botAnsibleLogin{Name: h, Username: d.Username, Password: d.Password, PublicKey: d.PublicSSHKey})
	}
	if len(bad) > 0 {
		return nil, newErr(codeNotFound, "the platform has no usable device login for %s", strings.Join(bad, ", "))
	}
	return logins, nil
}

// startBotAnsibleAgent serves the platform's signer on <dir>/agent.sock for every host of the run.
// Each key signs through its own device; the private key never reaches this computer.
func startBotAnsibleAgent(ctx context.Context, fl *api.Fleet, grant, dir string, logins []botAnsibleLogin) (func(), error) {
	byKey := map[string]string{}
	keys := make([]sshsign.Key, 0, len(logins))
	for _, l := range logins {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(l.PublicKey) + "\n"))
		if err != nil {
			return nil, newErr(codeError, "the platform's public key for device %s is not an SSH key: %s", l.Name, oneLine(err.Error()))
		}
		byKey[string(pub.Marshal())] = l.Name
		keys = append(keys, sshsign.Key{Public: pub, Comment: l.Name})
	}
	sign := func(ctx context.Context, pub ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
		host, ok := byKey[string(pub.Marshal())]
		if !ok {
			return nil, errors.New("the agent was asked to sign with a key it does not hold")
		}
		blob, err := fl.SSHSign(ctx, grant, host, signDataB64(data), alg)
		if err != nil {
			return nil, err
		}
		return parseSSHSignature(blob, alg)
	}
	socket := filepath.Join(dir, "agent.sock")
	agentCtx, cancel := context.WithCancel(ctx)
	agent := sshsign.New(keys, sign)
	serveErr := make(chan error, 1)
	go func() { serveErr <- agent.Serve(agentCtx, socket) }()
	if err := waitForAgentSocket(socket, serveErr); err != nil {
		cancel()
		return nil, err
	}
	return func() {
		cancel()
		select {
		case <-serveErr:
		case <-time.After(2 * time.Second):
		}
	}, nil
}

// writeBotAnsibleInventory writes each host's public key and the run's inventory.json (0600), per
// contract 8: the agent socket, the public key, connection sharing for the run, and a wg-proxy
// ProxyCommand with the grant in its environment.
func writeBotAnsibleInventory(in botAnsibleRunInput, logins []botAnsibleLogin) (string, error) {
	exe, err := tnctlExe()
	if err != nil {
		return "", err
	}
	sock := filepath.Join(in.dir, "agent.sock")
	hub, _ := hubSettings("", "", in.domain)
	hostvars := map[string]any{}
	names := make([]string, 0, len(logins))
	for _, l := range logins {
		if err := os.WriteFile(filepath.Join(in.dir, l.Name+".pub"), []byte(strings.TrimSpace(l.PublicKey)+"\n"), 0o600); err != nil {
			return "", newErr(codeError, "cannot write the public key of device %s: %s", l.Name, oneLine(err.Error()))
		}
		proxy := buildProxyCommand(proxyArgs{
			Exe: exe, Namespace: in.ns, Device: l.Name, Port: 22,
			KnownHostsFile: filepath.Join(in.dir, "known_hosts-"+l.Name),
			StatusFile:     filepath.Join(in.dir, "wg-status-"+l.Name+".json"),
			HubURL:         hub,
		}, runtime.GOOS)
		vars := map[string]any{
			"ansible_host":     l.Name,
			"ansible_user":     l.Username,
			"ansible_ssh_args": botAnsibleSSHArgs(in.dir, in.ns, l.Name, sock, proxy),
			// The connection is pinned here as well as in the run's ansible.cfg: no inventory or
			// variable file a playbook reads can turn the device into a local or paramiko host, or
			// give ssh extra options of its own (contract 1.3).
			"ansible_connection":      "ssh",
			"ansible_ssh_common_args": "",
			"ansible_ssh_extra_args":  "",
			"ansible_ssh_executable":  "ssh",
		}
		if in.root && l.Password != "" {
			// The device's login password, only for a root grant, so sudo may ask for it.
			vars["ansible_become_pass"] = l.Password
		}
		hostvars[l.Name] = vars
		names = append(names, l.Name)
	}
	inv := map[string]any{
		"_meta": map[string]any{"hostvars": hostvars},
		"all":   map[string]any{"hosts": names, "vars": map[string]any{}},
	}
	body, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return "", newErr(codeError, "cannot build the run's inventory: %s", oneLine(err.Error()))
	}
	path := filepath.Join(in.dir, "inventory.json")
	if err := writeFileIfDifferent(path, append(body, '\n'), 0o600); err != nil {
		return "", newErr(codeError, "cannot write the run's inventory: %s", oneLine(err.Error()))
	}
	return path, nil
}

// botAnsibleSSHArgs is one host's ansible_ssh_args: the run's agent (the platform signs), the
// public key, connection sharing for the run, the host-key pin, and the ProxyCommand that carries
// the grant to the device.
func botAnsibleSSHArgs(dir, ns, host, sock, proxy string) string {
	// -F none comes first: no ssh configuration file is read, so nothing listed in the user's own
	// config (SendEnv, IdentityFile, Match exec) can reach the device. Every option tnctl needs is
	// on this line.
	return strings.Join([]string{
		"-F none",
		"-o IdentityAgent=" + shlexWord(sock),
		"-o IdentitiesOnly=yes",
		"-o IdentityFile=" + shlexWord(filepath.Join(dir, host+".pub")),
		"-o ControlMaster=auto",
		"-o ControlPersist=30",
		"-o ControlPath=" + shlexWord(filepath.Join(dir, "cm-%C")),
		"-o UserKnownHostsFile=" + shlexWord(filepath.Join(dir, "known_hosts-"+host)),
		"-o StrictHostKeyChecking=yes",
		"-o HostKeyAlias=" + shlexWord(wgapi.KnownHostsAlias(ns, host)),
		"-o ServerAliveInterval=30",
		"-o ClearAllForwardings=yes",
		"-o PermitLocalCommand=no",
		"-o ForwardAgent=no",
		`-o ProxyCommand="` + dqQuote(proxy) + `"`,
	}, " ")
}

// writeBotAnsibleShim writes the inventory shim the tool runs: this tnctl's ansible-inventory, with
// no flags (bot mode refuses --domain and --config) and the run's grant in its environment.
func writeBotAnsibleShim(dir string) (string, error) {
	exe, err := tnctlExe()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "inventory")
	content := "#!/bin/sh\nexec " + shlexWord(exe) + " ansible-inventory \"$@\"\n"
	if err := writeFileIfDifferent(path, []byte(content), 0o700); err != nil {
		return "", newErr(codeError, "cannot write the inventory shim: %s", oneLine(err.Error()))
	}
	return path, nil
}

// closeBotAnsibleMasters ends each host's shared ssh connection, best effort: the tool may leave
// its masters behind, and they would hold the device's tunnel open.
func closeBotAnsibleMasters(dir string, logins []botAnsibleLogin) {
	control := filepath.Join(dir, "cm-%C")
	// The cleanup gets the same cleaned environment as the run, with no grant, no act report and no
	// ssh agent; it runs no ansible, so it gets no ANSIBLE_CONFIG either.
	env := botAnsibleEnv("", "")
	for _, l := range logins {
		ctx, cancel := context.WithTimeout(context.Background(), ansibleControlTimeout)
		c := exec.CommandContext(ctx, "ssh", "-F", "none", "-O", "exit", "-o", "ControlPath="+control, l.Username+"@"+l.Name)
		c.Env = env
		c.Stdout, c.Stderr = io.Discard, io.Discard
		_ = c.Run()
		cancel()
	}
}

// clearBotAnsiblePasswords rewrites the run's inventory without the devices' become passwords, as
// soon as the tool has exited: a copy of the logins with no password keeps every other host
// variable exactly as it was.
func clearBotAnsiblePasswords(in botAnsibleRunInput, logins []botAnsibleLogin) {
	redacted := make([]botAnsibleLogin, len(logins))
	for i, l := range logins {
		l.Password = ""
		redacted[i] = l
	}
	_, _ = writeBotAnsibleInventory(in, redacted)
}

// botToolExit is a tool's own exit status that tnctl answers with a different code: Error is
// tnctl's message, and an approval's card posts the tool's raw status (resultExit).
type botToolExit struct {
	code int
	err  error
}

func (e *botToolExit) Error() string { return e.err.Error() }
func (e *botToolExit) Unwrap() error { return e.err }

// botAnsibleExit maps the tool's own exit status: a wg-proxy refusal first, then ansible's 8 (a
// host was unreachable or failed) and the codes tnctl reserves to itself, then the tool's own.
func botAnsibleExit(code int, in botAnsibleRunInput) error {
	if refusal := botAnsibleRefusal(in); refusal != nil {
		return refusal
	}
	return botAnsibleExitCode(code)
}

// botAnsibleExitCode is botAnsibleExit without the wg-proxy refusal files: the listing phase has
// none, and a listing's 8, 6, 9, 10 and 11 collide with tnctl's own codes just the same.
func botAnsibleExitCode(code int) error {
	var err error
	switch code {
	case codeConflict: // 8: ansible's "a host was unreachable or failed"
		err = newErr(codeError, "ansible exited 8 (a host was unreachable or failed)")
	case codeAuth, codeRateLimit, codeWaiting, codeDeclined: // 6, 9, 10, 11 are tnctl's own
		err = newErr(codeError, "the command itself exited %d", code)
	default:
		return &exitError{code: code}
	}
	return &botToolExit{code: code, err: err}
}

// botAnsibleRefusal reads every host's wg-proxy status file, in host order. A refusal is printed
// for its host and the run ends at the first one's code (contract 5.4).
func botAnsibleRefusal(in botAnsibleRunInput) error {
	first := 0
	var lines []string
	for _, h := range in.hosts {
		st, code, ok := readStatusFile(filepath.Join(in.dir, "wg-status-"+h+".json"))
		if !ok {
			continue
		}
		e := deviceRefusal(st, code, "", in.ns, h)
		if first == 0 {
			first = exitCodeOf(e)
		}
		lines = append(lines, h+": "+e.Error())
	}
	if len(lines) == 0 {
		return nil
	}
	for _, l := range lines {
		_, _ = fmt.Fprintln(in.stderr, "tnctl: "+l)
	}
	return &exitError{code: first}
}

// runBotAnsibleInventory is `tnctl ansible-inventory` in bot mode: the shim a bot's ansible run
// starts. It needs the run's grant and reads only the run's inventory.json.
func runBotAnsibleInventory(cmd *cobra.Command) error {
	if strings.TrimSpace(os.Getenv(envBotDeviceGrant)) == "" {
		return newErr(codeAuth, "tnctl ansible-inventory needs a device grant in bot mode; tnctl starts it itself from a device command")
	}
	if ansibleList == (ansibleHost != "") {
		return usageErr("exactly one of --list or --host is required")
	}
	path := strings.TrimSpace(os.Getenv(envAnsibleInventoryFile))
	if err := checkBotInventoryPath(path); err != nil {
		return err
	}
	if ansibleHost != "" {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "{}")
		return err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return newErr(codeAuth, "cannot read %s: %s", envAnsibleInventoryFile, oneLine(err.Error()))
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(cmd.OutOrStdout(), f)
	return err
}

// checkBotInventoryPath requires the shim's inventory to be the run's own file: the absolute path
// of inventory.json directly inside a 0700 $TMPDIR/tnctl-ansible-* directory of this user, and the
// file a 0600 regular file that is not a symlink. Anything else could read a file the playbook
// named.
func checkBotInventoryPath(path string) error {
	const name = "inventory.json"
	if path == "" || !filepath.IsAbs(path) || filepath.Base(path) != name {
		return newErr(codeAuth, "%s must be the absolute path of the run's %s", envAnsibleInventoryFile, name)
	}
	dir := filepath.Dir(path)
	prefix := filepath.Join(os.TempDir(), "tnctl-ansible-")
	rest := strings.TrimPrefix(dir, prefix)
	if rest == dir || rest == "" || strings.ContainsAny(rest, `/\`) {
		return newErr(codeAuth, "%s is outside the device run's directory", envAnsibleInventoryFile)
	}
	di, err := os.Lstat(dir)
	if err != nil || di.Mode()&os.ModeSymlink != 0 || !di.IsDir() || di.Mode().Perm() != 0o700 || !ownedByMe(di) {
		return newErr(codeAuth, "the device run's directory is not a 0700 directory of this user")
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return newErr(codeAuth, "%s is not a 0600 regular file", envAnsibleInventoryFile)
	}
	return nil
}
