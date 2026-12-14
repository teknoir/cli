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
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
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
	// botAnsibleMaxDevices and botAnsibleMaxForks bound a bot's ansible run: the hub admits at most
	// 20 client sessions per bot, and each host's ssh master holds one while it is idle for
	// ControlPersist. 16 leaves the bot room for its own other tunnels.
	botAnsibleMaxDevices = 16
	botAnsibleMaxForks   = 16
)

// botAnsibleDevicesErr is the refusal of an ansible run over more devices than a bot may hold.
func botAnsibleDevicesErr(n int) error {
	return usageErr("a TeknoirBot runs ansible on at most %d devices at a time: split the run with --limit (%d listed)", botAnsibleMaxDevices, n)
}

// botAnsibleForksErr is the refusal of more forks than a bot's hub session cap leaves it.
func botAnsibleForksErr(v string) error {
	return usageErr("a TeknoirBot runs ansible with at most %d forks (--forks %s): use --forks %d or less", botAnsibleMaxForks, v, botAnsibleMaxForks)
}

var (
	// ansibleRunCap bounds one bot ansible run.
	ansibleRunCap = 10 * time.Minute
	// ansibleListTimeout bounds the --list-hosts run that produces the check's devices.
	ansibleListTimeout = 2 * time.Minute
	// ansibleControlTimeout bounds the ssh -O exit of one host at the end of a run.
	ansibleControlTimeout = 5 * time.Second
)

// botToolWaitDelay is how long the tool's Wait may hold on after the tool itself is gone: a child
// that still holds the tool's stdout is no reason to wait for it.
var botToolWaitDelay = 2 * time.Second

// runBotAnsible runs ansible or ansible-playbook for a TeknoirBot: the argv rules first, then the
// listing phase over the namespace's devices, one device check, then the run with a grant.
func runBotAnsible(cmd *cobra.Command, tool string, args []string, botNS string) error {
	// 1. The argv rules come before anything else: an argv that names its own connection, user,
	// keys or inventory is refused before the listing phase and before the check.
	if err := checkBotAnsibleArgv(args); err != nil {
		return err
	}
	if cmd.Root().PersistentFlags().Changed("domain") || cmd.Root().PersistentFlags().Changed("config") {
		if on, _, _, _ := relayEnabled(); on {
			return usageErr("bot mode uses $TEKNOIRBOT_RELAY; --domain and --config are not used")
		}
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
	// Every -e @file is copied into the run's directory and the argv names the copy: the file that
	// was checked is the file both the listing and the run read, whatever happens to the original.
	runArgs, err := snapshotBotExtraVarFiles(args, dir)
	if err != nil {
		return err
	}
	// The approved playbook sha must describe the bytes ansible reads. The main playbook is copied
	// next to the original (so its relative roles, includes and vars files still resolve) and the
	// argv names the copy; when the directory cannot be written, the original is re-read and
	// re-hashed right before the start instead, and a changed one is refused (exit 2).
	runPlaybook, runSHA := "", ""
	if tool == "ansible-playbook" {
		if snap, ok := snapshotBotPlaybook(playbook, playbookData); ok {
			runArgs = withBotAnsiblePlaybook(runArgs, snap)
			defer func() { _ = os.Remove(snap) }()
		} else {
			sum := sha256.Sum256(playbookData)
			runPlaybook, runSHA = playbook, hex.EncodeToString(sum[:])
		}
	}

	hosts, err := botAnsibleListHosts(ctx, fl, bin, dir, runArgs, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		return newErr(codeNotFound, "no device matches")
	}
	// The hub gives a bot 20 client sessions, and each host's master holds one: a larger run is
	// refused before the check, where the person would otherwise approve a run that cannot finish.
	if len(hosts) > botAnsibleMaxDevices {
		return botAnsibleDevicesErr(len(hosts))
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
			domain: domain, ns: ns, hosts: hosts, root: root, args: runArgs,
			playbookPath: runPlaybook, playbookSHA: runSHA,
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
	if err := writeBotAnsibleListPin(dir); err != nil {
		return nil, err
	}
	listArgv := append([]string{"-i", hostsPath, "--list-hosts"}, args...)
	listArgv = append(listArgv, "-e", "@"+botAnsibleListPinPath(dir))
	c := exec.CommandContext(lctx, bin, listArgv...)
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

// ansibleMainPlaybookIndex is the index of the first positional argument of an argv (the main
// playbook), or -1. It reads the argv exactly as walkAnsibleArgs does, so the flag it skips and the
// argument it names are the same ones ansible's parser sees.
func ansibleMainPlaybookIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return -1
		case strings.HasPrefix(a, "--"):
			name, _, hasVal := strings.Cut(a[2:], "=")
			canonical, ok := ansibleLongOpts[name]
			if !ok {
				return -1
			}
			if !hasVal && ansibleLongValue[canonical] {
				i++
			}
		case len(a) > 1 && a[0] == '-':
			cluster := a[1:]
			for j := 0; j < len(cluster); j++ {
				canonical, ok := ansibleShortOpts[cluster[j]]
				if !ok {
					return -1
				}
				if ansibleLongValue[canonical] {
					if j+1 == len(cluster) {
						i++
					}
					break
				}
			}
		default:
			return i
		}
	}
	return -1
}

// withBotAnsiblePlaybook names copyPath in place of the main playbook of an ansible-playbook argv.
func withBotAnsiblePlaybook(args []string, copyPath string) []string {
	i := ansibleMainPlaybookIndex(args)
	if i < 0 {
		return args
	}
	out := append([]string{}, args...)
	out[i] = copyPath
	return out
}

// snapshotBotPlaybook copies the main playbook into a hidden file next to the original and returns
// its path: ansible reads the bytes the check hashed, and the playbook's relative roles, includes
// and vars files still resolve. The copy is 0600 and the caller removes it on every exit path. ok is
// false when the directory cannot be written, and the caller re-hashes the original instead.
func snapshotBotPlaybook(path string, data []byte) (string, bool) {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, "."+base+".tnctl-")
	if err != nil {
		return "", false
	}
	name := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr != nil || cerr != nil {
		_ = os.Remove(name)
		return "", false
	}
	return name, true
}

// checkBotPlaybookUnchanged re-reads the playbook and refuses (exit 2) when it is no longer the file
// the check approved: the person approved a sha, and that sha is what runs.
func checkBotPlaybookUnchanged(path, sum string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return newErr(codeError, "cannot read the playbook %s: %s", path, oneLine(err.Error()))
	}
	got := sha256.Sum256(b)
	if hex.EncodeToString(got[:]) != sum {
		return usageErr("the playbook %s changed after it was checked: run the command again so the person approves the new one", path)
	}
	return nil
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
			// Everything after -- is positional: tnctl's own -e, appended last, would be one too.
			return nil, usageErr("-- is not allowed for a TeknoirBot: tnctl adds its own --extra-vars after the argv")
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
		if name == "forks" {
			if n, cerr := strconv.Atoi(strings.TrimSpace(value)); cerr == nil && n > botAnsibleMaxForks {
				return botAnsibleForksErr(value)
			}
		}
		return nil
	})
	return err
}

// ansibleExtraVarFileMax caps an @file extra-vars file.
const ansibleExtraVarFileMax = 1 << 20

// botExtraVarsUsage is what every refusal of a -e value in bot mode tells the person to use.
const botExtraVarsUsage = "use -e key=value, -e '{...}' or -e @file"

// botExtraVarsYAMLUsage is the tail of a refusal of YAML constructs ansible's loader acts on.
const botExtraVarsYAMLUsage = botExtraVarsUsage + " without YAML tags, anchors or merge keys"

// botExtraVarsUsageErr is a refusal of a -e value with the accepted forms appended.
func botExtraVarsUsageErr(format string, args ...any) error {
	return usageErr("%s: %s", fmt.Sprintf(format, args...), botExtraVarsUsage)
}

// botExtraVarName is the name of a k=v extra var in bot mode: a plain variable name.
var botExtraVarName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

// botExtraVarRefusal is the refusal of an extra var that sets an ansible_* variable.
func botExtraVarRefusal(name string) error {
	return usageErr("--extra-vars may not set %s for a TeknoirBot: the platform gives each device's login, connection and inventory", name)
}

// isBotAnsibleVar reports a variable name that would set an ansible_* variable, in any case.
func isBotAnsibleVar(name string) bool {
	const prefix = "ansible_"
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

// checkBotExtraVars is the strict bot-mode reading of one -e/--extra-vars value. Mirroring
// ansible's reading has failed twice, so a bot accepts only forms ansible cannot read differently:
// @file, a value whose raw first byte is { and no other, and plain k=v words with no escape and no
// leading whitespace. Escapes, line breaks, leading whitespace and a top-level list are refused
// rather than mirrored, so nothing that reaches ansible can hide an ansible_* name in them.
func checkBotExtraVars(value string) error {
	if value == "" {
		return nil
	}
	if strings.ContainsAny(value, "\\\n\t\r") {
		return botExtraVarsUsageErr("--extra-vars %q: an escape or a line break is not accepted in bot mode", value)
	}
	if value[0] == ' ' {
		return botExtraVarsUsageErr("--extra-vars %q: leading whitespace is not accepted in bot mode", value)
	}
	switch value[0] {
	case '@':
		_, err := botExtraVarsFile(value)
		return err
	case '[':
		return botExtraVarsUsageErr("--extra-vars %s: a top-level list is not a map of variables", value)
	case '{':
		if what := botYAMLRefusal([]byte(value)); what != "" {
			return usageErr("--extra-vars %s: %s: %s", value, what, botExtraVarsYAMLUsage)
		}
		m, ok := botExtraVarsMap([]byte(value))
		if !ok {
			return botExtraVarsUsageErr("--extra-vars %s: inline variables must be a map", value)
		}
		return refusedAnsibleVars(m, botExtraVarRefusal)
	}
	return checkBotExtraVarsWords(value)
}

// botExtraVarsFile reads an @file extra-var value and returns its bytes when the file is a regular
// file a person can read that parses as a map of variables with no top-level ansible_* name. The
// file is opened once, without following a symlink, so the bytes checked are the bytes returned.
func botExtraVarsFile(value string) ([]byte, error) {
	path := strings.TrimPrefix(value, "@")
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow|openNonBlock, 0)
	if err != nil {
		return nil, usageErr("--extra-vars %s: cannot read the file", value)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, usageErr("--extra-vars %s: cannot read the file", value)
	}
	if fi.Size() > ansibleExtraVarFileMax {
		return nil, usageErr("--extra-vars %s: the file is too large", value)
	}
	b, err := io.ReadAll(io.LimitReader(f, ansibleExtraVarFileMax+1))
	if err != nil {
		return nil, usageErr("--extra-vars %s: cannot read the file", value)
	}
	if len(b) > ansibleExtraVarFileMax {
		return nil, usageErr("--extra-vars %s: the file is too large", value)
	}
	if what := botYAMLRefusal(b); what != "" {
		return nil, usageErr("--extra-vars %s: %s: %s", value, what, botExtraVarsYAMLUsage)
	}
	m, ok := botExtraVarsMap(b)
	if !ok {
		return nil, usageErr("--extra-vars %s: the file is not a map of variables", value)
	}
	if err := refusedAnsibleVars(m, botExtraVarRefusal); err != nil {
		return nil, err
	}
	return b, nil
}

// botYAMLRefusal returns what in b ansible's YAML loader would act on but tnctl's reading of the
// text would not, or "" when there is nothing (or b is not YAML at all). ansible's loader merges a
// YAML merge key and honours a tag: `{!!merge x: {ansible_become: true}}` sets ansible_become while
// a plain map read sees only the key x, and an anchored alias repeats a value's text under another
// key. JSON has none of these constructs, so a value only JSON parses (a YAML error) is fine.
func botYAMLRefusal(b []byte) string {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return ""
	}
	return botYAMLRefusalNode(&doc)
}

// botYAMLRefusalNode walks n for an alias, an anchored value, an explicit tag or a merge key.
func botYAMLRefusalNode(n *yaml.Node) string {
	if n.Kind == yaml.AliasNode {
		return "a YAML alias (*) is not accepted in bot mode"
	}
	if n.Anchor != "" {
		return "a YAML anchor (&) is not accepted in bot mode"
	}
	if n.Style&yaml.TaggedStyle != 0 {
		return fmt.Sprintf("the YAML tag %s is not accepted in bot mode", n.Tag)
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			// A merge key is `<<`, plain or quoted, or any key ansible's loader resolves to !!merge.
			if k := n.Content[i]; k.Value == "<<" || k.Tag == "!!merge" {
				return "a YAML merge key (<<) is not accepted in bot mode"
			}
		}
	}
	for _, c := range n.Content {
		if what := botYAMLRefusalNode(c); what != "" {
			return what
		}
	}
	return ""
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

// checkBotExtraVarsWords is the k=v form: space-separated words (quotes group one value, as
// ansible's parse_kv reads them), each one a plain variable name assigned a value.
func checkBotExtraVarsWords(value string) error {
	for _, word := range ansibleSplitArgs(value) {
		name, _, ok := strings.Cut(word, "=")
		if !ok || !botExtraVarName.MatchString(name) {
			return botExtraVarsUsageErr("--extra-vars %q: %q is not key=value", value, word)
		}
		if isBotAnsibleVar(name) {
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

// refusedAnsibleVars refuses an extra-vars map with a top-level ansible_* key, in any case.
func refusedAnsibleVars(m map[string]any, refuse func(string) error) error {
	for k := range m {
		if isBotAnsibleVar(k) {
			return refuse(k)
		}
	}
	return nil
}

// snapshotBotExtraVarFiles copies every -e @file into the run's directory and rewrites the argv to
// name the copy: the file is read once, checked, and the tool reads only that copy, so a change to
// the original after the check cannot reach the run. A value that is not a file is left alone.
func snapshotBotExtraVarFiles(args []string, dir string) ([]string, error) {
	n := 0
	snapshot := func(value string) (string, error) {
		if !strings.HasPrefix(value, "@") {
			return value, nil
		}
		b, err := botExtraVarsFile(value)
		if err != nil {
			return "", err
		}
		n++
		path := filepath.Join(dir, fmt.Sprintf("ev-%d.yml", n))
		if err := writeFileIfDifferent(path, b, 0o600); err != nil {
			return "", newErr(codeError, "cannot copy the extra vars file: %s", oneLine(err.Error()))
		}
		return "@" + path, nil
	}
	out := make([]string, 0, len(args)+2)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			// Refused by checkBotAnsibleArgv already; never rewrite past it.
			out = append(out, args[i:]...)
			return out, nil
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasVal := strings.Cut(a[2:], "=")
			if ansibleLongOpts[name] != "extra-vars" {
				out = append(out, a)
				continue
			}
			if !hasVal {
				out = append(out, a)
				if i+1 < len(args) {
					i++
					nv, err := snapshot(args[i])
					if err != nil {
						return nil, err
					}
					out = append(out, nv)
				}
				continue
			}
			nv, err := snapshot(val)
			if err != nil {
				return nil, err
			}
			out = append(out, "--extra-vars="+nv)
			continue
		}
		if len(a) > 1 && a[0] == '-' {
			rewritten := false
			cluster := a[1:]
			for j := 0; j < len(cluster); j++ {
				canonical, ok := ansibleShortOpts[cluster[j]]
				if !ok || !ansibleLongValue[canonical] {
					continue
				}
				if canonical != "extra-vars" {
					break
				}
				rewritten = true
				if j+1 < len(cluster) {
					nv, err := snapshot(strings.TrimPrefix(cluster[j+1:], "="))
					if err != nil {
						return nil, err
					}
					out = append(out, "-"+cluster[:j+1]+nv)
				} else if i+1 < len(args) {
					nv, err := snapshot(args[i+1])
					if err != nil {
						return nil, err
					}
					out = append(out, a, nv)
					i++
				} else {
					out = append(out, a)
				}
				break
			}
			if !rewritten {
				out = append(out, a)
			}
			continue
		}
		out = append(out, a)
	}
	return out, nil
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

// The run's extra-vars pin: a 0600 file in the run's directory that tnctl appends as the last -e of
// the tool's argv, so its values win at extra-vars precedence over every inventory variable, every
// host_vars/group_vars file next to the playbook or the inventory, and every play var (contract
// 1.3). ansible merges -e left to right, so the last one is the last word.
const (
	botAnsiblePinHostTemplate    = "{{ tnctl_hosts[inventory_hostname].host }}"
	botAnsiblePinUserTemplate    = "{{ tnctl_hosts[inventory_hostname].user }}"
	botAnsiblePinSSHArgsTemplate = "{{ tnctl_hosts[inventory_hostname].ssh_args }}"
	// A host without a password has no become_pass key at all, so the template defaults to "": an
	// empty password keeps sudo's -n, so a passwordless sudo still works on a mixed fleet.
	botAnsiblePinBecomePassTemplate = "{{ tnctl_hosts[inventory_hostname].become_pass | default('') }}"
)

// botAnsiblePinPath is the run's extra-vars pin; botAnsibleListPinPath is the listing's, which holds
// only the connection keys (the logins are not known yet).
func botAnsiblePinPath(dir string) string     { return filepath.Join(dir, "pin.json") }
func botAnsibleListPinPath(dir string) string { return filepath.Join(dir, "pin-list.json") }

// botAnsiblePinVar is one variable of the pin with a fixed value.
type botAnsiblePinVar struct {
	name  string
	value any
}

// botAnsiblePinVars is every name ansible's connection/ssh and become/sudo options read, each pinned
// to a fixed value: the union of their vars: lists in ansible-core 2.18.20 (the council image) and
// 2.21.5 (the dev host), with the values resolved against both by their own config manager. Pinning
// one name of an option is not enough: ConfigManager._loop_entries walks the vars: list in order and
// keeps the LAST name the variables define, whatever its precedence, so a host_vars/group_vars entry
// for a later alias (`ansible_ssh_user`, `ansible_ssh_private_key_file`, `ansible_sftp_executable`)
// beats a pin of the first one. Every alias therefore gets the same value. The per-host templates
// (host, remote_user, ssh_args, become_pass) are in botAnsiblePinTemplated; this table is the rest.
//
// option                 vars                                                              pin
// connection/ssh:
//
//	control_path           ansible_control_path                                               ""
//	control_path_dir       ansible_control_path_dir                                           "~/.ansible/cp"
//	host                   inventory_hostname                                                 unpinned: the magic name ansible always defines; it comes first in the vars: list, so the pinned aliases after it win
//	                       ansible_host, ansible_ssh_host,                                    host template
//	                       delegated_vars['ansible_host'], delegated_vars['ansible_ssh_host']  host template (2.18.20 lists these two names too)
//	host_key_checking      ansible_host_key_checking, ansible_ssh_host_key_checking           true
//	password               ansible_password, ansible_ssh_pass, ansible_ssh_password            "" (the platform's login uses the key, never a password)
//	password_mechanism     ansible_ssh_password_mechanism (2.21.5 only)                       "ssh_askpass"
//	pipelining             ansible_pipelining, ansible_ssh_pipelining                         false
//	pkcs11_provider        ansible_ssh_pkcs11_provider                                        ""
//	port                   ansible_port, ansible_ssh_port                                     22
//	private_key            ansible_private_key, ansible_ssh_private_key                      "" (2.21.5 only)
//	private_key_file       ansible_private_key_file, ansible_ssh_private_key_file              ""
//	private_key_passphrase ansible_private_key_passphrase, ansible_ssh_private_key_passphrase  ""
//	reconnection_retries   ansible_ssh_retries                                                0
//	remote_user            ansible_user, ansible_ssh_user                                     user template
//	scp_executable         ansible_scp_executable                                             "scp"
//	scp_extra_args         ansible_scp_extra_args                                             ""
//	sftp_batch_mode        ansible_sftp_batch_mode                                            true
//	sftp_executable        ansible_sftp_executable                                            "sftp"
//	sftp_extra_args        ansible_sftp_extra_args                                            ""
//	ssh_args               ansible_ssh_args                                                   ssh args template
//	ssh_common_args        ansible_ssh_common_args                                            ""
//	ssh_executable         ansible_ssh_executable                                             "ssh"
//	ssh_extra_args         ansible_ssh_extra_args                                             ""
//	ssh_transfer_method    ansible_ssh_transfer_method                                         "smart"
//	sshpass_prompt         ansible_sshpass_prompt                                             ""
//	timeout                ansible_ssh_timeout                                                10
//	use_tty                ansible_ssh_use_tty                                                 true
//	verbosity              ansible_ssh_verbosity                                               0
//
// become/sudo (ansible_become_method itself is pinned to "sudo" below):
//
//	become_exe             ansible_become_exe, ansible_sudo_exe                              "sudo"
//	become_flags           ansible_become_flags, ansible_sudo_flags                          "-H -S -n"
//	become_pass            ansible_become_pass, ansible_become_password, ansible_sudo_pass     "" (the host's login password only for a root grant, as a template)
//	become_user            ansible_become_user, ansible_sudo_user                            unpinned: it is the user the person asked to become, and root detection already covers it
//	sudo_chdir             ansible_sudo_chdir (2.21.5 only)                                   unpinned: it changes only the remote working directory, not the target, the user, the credential or the executable
//
// ssh_args carries ControlPath, so control_path and control_path_dir are never used; they are
// pinned anyway. Regenerate this table (and the test's copy) if the council image's ansible-core
// changes.
var botAnsiblePinVars = []botAnsiblePinVar{
	// connection/ssh
	{"ansible_control_path", ""},
	{"ansible_control_path_dir", "~/.ansible/cp"},
	{"ansible_host_key_checking", true},
	{"ansible_ssh_host_key_checking", true},
	{"ansible_password", ""},
	{"ansible_ssh_pass", ""},
	{"ansible_ssh_password", ""},
	{"ansible_ssh_password_mechanism", "ssh_askpass"},
	{"ansible_pipelining", false},
	{"ansible_ssh_pipelining", false},
	{"ansible_ssh_pkcs11_provider", ""},
	{"ansible_port", 22},
	{"ansible_ssh_port", 22},
	{"ansible_private_key", ""},
	{"ansible_ssh_private_key", ""},
	{"ansible_private_key_file", ""},
	{"ansible_ssh_private_key_file", ""},
	{"ansible_private_key_passphrase", ""},
	{"ansible_ssh_private_key_passphrase", ""},
	{"ansible_ssh_retries", 0},
	{"ansible_scp_executable", "scp"},
	{"ansible_scp_extra_args", ""},
	{"ansible_sftp_batch_mode", true},
	{"ansible_sftp_executable", "sftp"},
	{"ansible_sftp_extra_args", ""},
	{"ansible_ssh_common_args", ""},
	{"ansible_ssh_executable", "ssh"},
	{"ansible_ssh_extra_args", ""},
	{"ansible_ssh_transfer_method", "smart"},
	{"ansible_sshpass_prompt", ""},
	{"ansible_ssh_timeout", 10},
	{"ansible_ssh_use_tty", true},
	{"ansible_ssh_verbosity", 0},
	// become/sudo
	{"ansible_become_exe", "sudo"},
	{"ansible_sudo_exe", "sudo"},
	{"ansible_become_flags", "-H -S -n"},
	{"ansible_sudo_flags", "-H -S -n"},
	{"ansible_become_pass", ""},
	{"ansible_become_password", ""},
	{"ansible_sudo_pass", ""},
}

// botAnsiblePinTemplated are the pin's per-host variables: every alias of host, remote_user and
// ssh_args, as templates over tnctl_hosts, so one pin serves every host and delegating to another
// fleet host keeps that host's login.
func botAnsiblePinTemplated() map[string]string {
	return map[string]string{
		"ansible_host":                       botAnsiblePinHostTemplate,
		"ansible_ssh_host":                   botAnsiblePinHostTemplate,
		"delegated_vars['ansible_host']":     botAnsiblePinHostTemplate,
		"delegated_vars['ansible_ssh_host']": botAnsiblePinHostTemplate,
		"ansible_user":                       botAnsiblePinUserTemplate,
		"ansible_ssh_user":                   botAnsiblePinUserTemplate,
		"ansible_ssh_args":                   botAnsiblePinSSHArgsTemplate,
	}
}

// botAnsiblePinBecomeTemplated are the pin's names for the become password, all templates over
// tnctl_hosts, set only for a root grant.
var botAnsiblePinBecomeTemplated = []string{
	"ansible_become_pass",
	"ansible_become_password",
	"ansible_sudo_pass",
}

// botAnsiblePinStatic are the connection keys every bot ansible run pins: the transport, sudo as the
// become method, and every variable of every connection/ssh and become/sudo option, aliases
// included, each to a value that cannot change the target, the user, the credential, the executable
// or run a local command (see the table above). The per-host values are added by
// writeBotAnsiblePin.
func botAnsiblePinStatic() map[string]any {
	pin := make(map[string]any, len(botAnsiblePinVars)+len(botAnsiblePinTemplated())+1)
	for _, v := range botAnsiblePinVars {
		pin[v.name] = v.value
	}
	pin["ansible_connection"] = "ssh"
	pin["ansible_become_method"] = "sudo"
	return pin
}

// writeBotAnsibleListPin writes the listing run's pin: the connection keys only.
func writeBotAnsibleListPin(dir string) error {
	body, err := json.MarshalIndent(botAnsiblePinStatic(), "", "  ")
	if err != nil {
		return newErr(codeError, "cannot build the listing's extra vars pin: %s", oneLine(err.Error()))
	}
	if err := writeFileIfDifferent(botAnsibleListPinPath(dir), append(body, '\n'), 0o600); err != nil {
		return newErr(codeError, "cannot write the listing's extra vars pin: %s", oneLine(err.Error()))
	}
	return nil
}

// writeBotAnsiblePin writes the run's pin: the connection keys, the per-host login and ssh args
// (templates over tnctl_hosts, so one file serves every host) and, for a root grant, the become
// password. The run rewrites it without the passwords once the tool is gone.
func writeBotAnsiblePin(in botAnsibleRunInput, logins []botAnsibleLogin) error {
	exe, err := tnctlExe()
	if err != nil {
		return err
	}
	hub, _ := hubSettings("", "", in.domain)
	hosts := make(map[string]any, len(logins))
	becomePass := false
	for _, l := range logins {
		h := map[string]any{
			"host":     l.Name,
			"user":     l.Username,
			"ssh_args": botAnsibleHostSSHArgs(in, exe, hub, l.Name),
		}
		if in.root && l.Password != "" {
			h["become_pass"] = l.Password
			becomePass = true
		}
		hosts[l.Name] = h
	}
	pin := botAnsiblePinStatic()
	pin["tnctl_hosts"] = hosts
	for name, tmpl := range botAnsiblePinTemplated() {
		pin[name] = tmpl
	}
	if becomePass {
		for _, name := range botAnsiblePinBecomeTemplated {
			pin[name] = botAnsiblePinBecomePassTemplate
		}
	}
	body, err := json.MarshalIndent(pin, "", "  ")
	if err != nil {
		return newErr(codeError, "cannot build the run's extra vars pin: %s", oneLine(err.Error()))
	}
	if err := writeFileIfDifferent(botAnsiblePinPath(in.dir), append(body, '\n'), 0o600); err != nil {
		return newErr(codeError, "cannot write the run's extra vars pin: %s", oneLine(err.Error()))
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
	// playbookPath and playbookSHA bind the run to the approved bytes when the playbook could not be
	// copied next to itself: the original is re-read and re-hashed right before the start, and a
	// changed one is refused (exit 2). Empty when the run reads a snapshot instead.
	playbookPath, playbookSHA string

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
	if err := writeBotAnsiblePin(in, logins); err != nil {
		return err
	}
	shim, err := writeBotAnsibleShim(in.dir)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, ansibleRunCap)
	defer cancel()
	// The pin is the last -e of the tool's argv: whatever the argv, the inventory or a variable
	// file says, the connection and the login are tnctl's.
	argv := append([]string{"-i", shim}, in.args...)
	argv = append(argv, "-e", "@"+botAnsiblePinPath(in.dir))
	c := exec.Command(in.bin, argv...)
	c.Env = append(botAnsibleEnv(in.grant, botAnsibleConfigPath(in.dir)), envAnsibleInventoryFile+"="+invPath)
	c.Stdin, c.Stdout, c.Stderr = in.stdin, in.stdout, in.stderr
	// The tool gets a process group of its own, so a signal, the cap and the cleanup end everything
	// it started; WaitDelay bounds Wait when a grandchild still holds one of its pipes.
	setProcessGroup(c)
	c.WaitDelay = botToolWaitDelay
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	// The approved playbook sha is the one that runs: when the copy could not be made, the original
	// is the playbook, and it must still be the bytes the check carried.
	if in.playbookPath != "" {
		if err := checkBotPlaybookUnchanged(in.playbookPath, in.playbookSHA); err != nil {
			return err
		}
	}
	if err := c.Start(); err != nil {
		return newErr(codeError, "cannot run %s: %s", in.tool, oneLine(err.Error()))
	}
	pid := c.Process.Pid
	defer killProcessGroup(pid)
	waited := make(chan error, 1)
	go func() { waited <- c.Wait() }()

	signalled := false
	var runErr error
	select {
	case runErr = <-waited:
	case sig := <-sigs:
		// A signal to tnctl goes to the tool's whole group, which gets botForwardGrace to end;
		// then the group is killed. The answer is 130, never the tool's own status.
		signalled = true
		signalProcessGroup(pid, sig)
		runErr = waitForwardGrace(waited, pid)
	case <-runCtx.Done():
		if ctx.Err() != nil {
			// tnctl itself was stopped: the same grace for the tool's group.
			signalled = true
			signalProcessGroup(pid, syscall.SIGTERM)
			runErr = waitForwardGrace(waited, pid)
			break
		}
		// The 10m cap: SIGTERM to the group and botForwardGrace to end, then SIGKILL.
		signalProcessGroup(pid, syscall.SIGTERM)
		runErr = waitForwardGrace(waited, pid)
	}
	// The devices' become passwords are not needed once the tool is gone: drop them before the
	// masters are closed, so nothing that runs after the tool can read them.
	clearBotAnsiblePasswords(in, logins)
	closeBotAnsibleMasters(in.dir, logins)
	if signalled {
		return interrupted()
	}
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return timedOut(ansibleRunCap)
	}
	// A child that held one of the tool's pipes past WaitDelay is no failure of the tool's.
	if runErr == nil || errors.Is(runErr, exec.ErrWaitDelay) {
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
	hub, _ := hubSettings("", "", in.domain)
	hostvars := map[string]any{}
	names := make([]string, 0, len(logins))
	for _, l := range logins {
		if err := os.WriteFile(filepath.Join(in.dir, l.Name+".pub"), []byte(strings.TrimSpace(l.PublicKey)+"\n"), 0o600); err != nil {
			return "", newErr(codeError, "cannot write the public key of device %s: %s", l.Name, oneLine(err.Error()))
		}
		vars := map[string]any{
			"ansible_host":     l.Name,
			"ansible_user":     l.Username,
			"ansible_ssh_args": botAnsibleHostSSHArgs(in, exe, hub, l.Name),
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

// botAnsibleHostSSHArgs is one host's ansible_ssh_args and the ProxyCommand behind it, for the
// inventory (as a host variable) and for the pin (at extra-vars precedence) alike.
func botAnsibleHostSSHArgs(in botAnsibleRunInput, exe, hub, host string) string {
	proxy := buildProxyCommand(proxyArgs{
		Exe: exe, Namespace: in.ns, Device: host, Port: 22,
		KnownHostsFile: filepath.Join(in.dir, "known_hosts-"+host),
		StatusFile:     filepath.Join(in.dir, "wg-status-"+host+".json"),
		HubURL:         hub,
	}, runtime.GOOS)
	return botAnsibleSSHArgs(in.dir, in.ns, host, filepath.Join(in.dir, "agent.sock"), proxy)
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

// clearBotAnsiblePasswords rewrites the run's inventory and pin without the devices' become
// passwords, as soon as the tool has exited: a copy of the logins with no password keeps every other
// host variable exactly as it was.
func clearBotAnsiblePasswords(in botAnsibleRunInput, logins []botAnsibleLogin) {
	redacted := make([]botAnsibleLogin, len(logins))
	for i, l := range logins {
		l.Password = ""
		redacted[i] = l
	}
	_, _ = writeBotAnsibleInventory(in, redacted)
	_ = writeBotAnsiblePin(in, redacted)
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
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow|openNonBlock, 0)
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
