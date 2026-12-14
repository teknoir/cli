package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
)

// Environment variables of bot mode and shared-desktop relay mode.
// Direct bot mode is on when TEKNOIRBOT_API and TNCTL_BOT_KEY_FILE are set.
// Relay mode is on when TEKNOIRBOT_RELAY is set (and direct bot mode and --as me are off).
const (
	envBotKeyFile   = "TNCTL_BOT_KEY_FILE"
	envBotAPI       = "TEKNOIRBOT_API"
	envBotRelay     = "TEKNOIRBOT_RELAY"
	envBotTaskToken = "TEKNOIRBOT_TASK_TOKEN"
	envProfile      = "TNCTL_PROFILE"
	envBotNamespace = "TEKNOIRBOT_NAMESPACE"
	envBotName      = "TEKNOIRBOT_NAME"
	envBotDomain    = "TEKNOIR_DOMAIN"
	// envBotTurn and envBotClaim are set only inside a council turn: what runs there may not
	// manage the bot itself.
	envBotTurn  = "TEKNOIRBOT_TURN"
	envBotClaim = "TEKNOIRBOT_CLAIM"
	// envBotDeviceGrant carries a device grant (tbg_…) from a command that passed the device check
	// to the ssh and wg-proxy children it starts. It is never given to anything else, and never
	// forwarded to the device.
	envBotDeviceGrant = "TEKNOIRBOT_DEVICE_GRANT"
	// envActReport is the path the council daemon gives a turn's tnctl: after each device check,
	// tnctl writes what was decided there so the daemon can tell a read from a change.
	envActReport = "TNCTL_ACT_REPORT"
)

// personalProfileActive reports whether the caller explicitly opted into their personal login
// (~/.config/tnctl/personal.yaml) via --as me or TNCTL_PROFILE=me (decision D2).
// Inside a council turn, TNCTL_PROFILE inherited from a user's shell profile is ignored so the
// Coder stays on the bot relay, and an explicit --as flag is refused.
func personalProfileActive() (bool, error) {
	flagVal := strings.TrimSpace(asProfile)
	if inCouncilTurn() {
		if flagVal != "" {
			return false, usageErr("--as is not allowed inside a council turn")
		}
		return false, nil
	}
	v := flagVal
	if v == "" {
		v = strings.TrimSpace(os.Getenv(envProfile))
	}
	switch strings.ToLower(v) {
	case "":
		return false, nil
	case "me":
		return true, nil
	default:
		return false, usageErr("invalid profile %q (only \"me\" is supported)", v)
	}
}

// personalConfigPath is the path where `tnctl login --personal` stores opt-in user credentials.
func personalConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "tnctl", "personal.yaml"), nil
}

// directBotEnabled reports whether direct bot mode (with the bot key file) is configured.
func directBotEnabled() (on bool, apiBase, ns, keyFile string) {
	apiBase = strings.TrimRight(strings.TrimSpace(os.Getenv(envBotAPI)), "/")
	keyFile = strings.TrimSpace(os.Getenv(envBotKeyFile))
	ns = strings.TrimSpace(os.Getenv(envBotNamespace))
	return apiBase != "" && keyFile != "", apiBase, ns, keyFile
}

// relayEnabled reports whether shared-desktop relay mode is active (TEKNOIRBOT_RELAY set, direct
// bot mode off, and --as me / TNCTL_PROFILE=me not active).
func relayEnabled() (on bool, relayBase, ns, taskToken string) {
	if direct, _, _, _ := directBotEnabled(); direct {
		return false, "", "", ""
	}
	if personal, err := personalProfileActive(); err == nil && personal {
		return false, "", "", ""
	}
	relayBase = strings.TrimRight(strings.TrimSpace(os.Getenv(envBotRelay)), "/")
	ns = strings.TrimSpace(os.Getenv(envBotNamespace))
	taskToken = strings.TrimSpace(os.Getenv(envBotTaskToken))
	return relayBase != "", relayBase, ns, taskToken
}

// botEnabled reports whether this tnctl runs in bot mode (direct key mode or shared-desktop relay
// mode), and its settings: the bot API's base, the bot's teamspace and the key file (empty in relay
// mode).
func botEnabled() (on bool, apiBase, ns, keyFile string) {
	if direct, apiBase, ns, keyFile := directBotEnabled(); direct {
		return true, apiBase, ns, keyFile
	}
	if relay, relayBase, ns, _ := relayEnabled(); relay {
		return true, relayBase + "/v1", ns, ""
	}
	return false, "", "", ""
}

// botMode is botEnabled with the teamspace required: a bot works only in its own, and a command that
// needs the fleet cannot work without it.
func botMode() (on bool, apiBase, ns, keyFile string, err error) {
	on, apiBase, ns, keyFile = botEnabled()
	if !on {
		return false, "", "", "", nil
	}
	if ns == "" {
		return false, "", "", "", usageErr("%s is not set: a TeknoirBot works only in its own teamspace", envBotNamespace)
	}
	return true, apiBase, ns, keyFile, nil
}

// botFleet is the fleet client of a bot: direct bot API with keyFile, or the council loopback relay
// when running in shared-desktop relay mode (keyFile == ""). It reads no login and no config file.
func botFleet(apiBase, ns, keyFile string) *api.Fleet {
	if keyFile == "" {
		if on, relayBase, _, taskToken := relayEnabled(); on {
			return api.NewRelayFleet(relayBase, ns, taskToken)
		}
	}
	return api.NewBotFleet(apiBase, ns, keyFile)
}

// botDomain is the domain bot mode reports: informational ($TEKNOIR_DOMAIN), the bot API's host when
// that is not set.
func botDomain() string {
	if d := strings.TrimSpace(os.Getenv(envBotDomain)); d != "" {
		return d
	}
	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv(envBotAPI)), "/")
	if i := strings.Index(apiBase, "://"); i >= 0 {
		host, _, _ := strings.Cut(apiBase[i+3:], "/")
		if h, _, ok := strings.Cut(host, ":"); ok {
			return h
		}
		return host
	}
	return ""
}

// checkBotNamespace refuses a -n/--namespace (or TNCTL_NAMESPACE) that names another teamspace than
// the bot's: a bot works only in its own.
func checkBotNamespace(want string) error {
	got := namespace
	if got == "" {
		got = os.Getenv("TNCTL_NAMESPACE")
	}
	if got != "" && got != want {
		return usageErr("a TeknoirBot works only in its own teamspace (%s)", want)
	}
	return nil
}

// deviceTurn is the turn and claim of the council turn this tnctl runs in. In direct bot mode both
// turn and claim are required; in relay mode a task token authorizes the command and the relay
// injects the authoritative turn and claim server-side.
func deviceTurn() (turn, claim string, ok bool) {
	turn = strings.TrimSpace(os.Getenv(envBotTurn))
	claim = strings.TrimSpace(os.Getenv(envBotClaim))
	if turn != "" && claim != "" {
		return turn, claim, true
	}
	if on, _, _, taskToken := relayEnabled(); on && taskToken != "" {
		return turn, "", true
	}
	return turn, claim, false
}

// deviceOutsideTurn is the refusal of a device command outside a council turn: exit 2, before any
// call. The daemon sets the turn and the claim; a person's shell sets neither.
func deviceOutsideTurn() error {
	if _, _, ok := deviceTurn(); ok {
		return nil
	}
	return usageErr("device commands run only inside a council turn")
}

// deviceInTurn reports whether this tnctl runs inside a council turn, with both the turn and the
// claim: the daemon sets them together.
func deviceInTurn() bool {
	_, _, ok := deviceTurn()
	return ok
}

// botShellErr reports whether err is a *cliError from a bot's device shell. In bot mode that shell
// is a device check, and its answer (a refusal, a pending approval, a wait) is a *cliError with its
// own exit code and text: that answer is the command's, and wrapping it as "cannot check the robot"
// would hide it. A person's ssh failures keep the WireGuard hint.
func botShellErr(err error) bool {
	if on, _, _, _ := botEnabled(); !on {
		return false
	}
	var ce *cliError
	return errors.As(err, &ce)
}

// botRefused are the commands a TeknoirBot may not run, matched on the command path's first word.
// They hold device logins, open tunnels no grant covers, or change what this computer is. The
// device commands (exec, logs, config --wait, wg status, port-forward, ansible, ansible-playbook)
// are handled in botPreRun, since only part of those groups is open to a bot.
var botRefused = map[string]bool{
	"login":       true,
	"ssh":         true,
	"socks-proxy": true,
	"bootstrap":   true,
	"add":         true,
	"domain":      true,
	"chat":        true,
}

// botRefusedText is the refusal's own text, for the commands whose reason is not a tunnel or a device
// login. Every other refused command gets botRefusedError's.
var botRefusedText = map[string]string{
	"chat": `"tnctl chat" is not available to a TeknoirBot: a bot does not use the person chat.`,
	"ssh":  `"tnctl ssh" is not available to a TeknoirBot: a bot has no terminal: use tnctl exec <device> -- <command>.`,
}

// botRefusedError is the refusal of such a command: exit code 6, the same as "not allowed". The
// text is looked up by the command's first word, so "chat threads" gets chat's.
func botRefusedError(path string) error {
	first, _, _ := strings.Cut(path, " ")
	if text, ok := botRefusedText[first]; ok {
		return newErr(codeAuth, "%s", text)
	}
	return newErr(codeAuth, "%q is not available to a TeknoirBot: it cannot open tunnels or hold device logins.", "tnctl "+path)
}

// botRefusedCouncil is the refusal of a council command a TeknoirBot may not run. Every person's
// council subcommand is refused, so a later one needs no edit here.
func botRefusedCouncil(path string) error {
	return newErr(codeAuth, "%q is not available to a TeknoirBot: only a person reads and changes a bot's council.", "tnctl "+path)
}

// botRefusedRoutine is the refusal of a routine command a TeknoirBot may not run: only a person
// creates, changes or runs routines.
func botRefusedRoutine(path string) error {
	return newErr(codeAuth, "%q is not available to a TeknoirBot: only a person reads and changes a bot's routines.", "tnctl "+path)
}

// botTurnRefused are the commands a council turn may not run at all: they manage or reach the bot
// itself (its council, routines, MCP server, agents, login or chat), which is the person's step,
// whatever flags come first on the line.
var botTurnRefused = map[string]bool{
	"council":    true,
	"routine":    true,
	"mcp":        true,
	"agent":      true,
	"login":      true,
	"chat":       true,
	"completion": true,
}

// inCouncilTurn reports whether this tnctl runs inside a council turn: the daemon set the turn,
// claim, or relay task token.
func inCouncilTurn() bool {
	return strings.TrimSpace(os.Getenv(envBotTurn)) != "" ||
		strings.TrimSpace(os.Getenv(envBotClaim)) != "" ||
		strings.TrimSpace(os.Getenv(envBotTaskToken)) != ""
}

// botPreRun refuses, in bot mode, the commands of botRefused, "ns" with an argument, every council
// command but the group's help and (in direct bot mode) "council serve", and every routine command
// but the group's help.
// It runs as rootCmd's PersistentPreRunE, so it sees the command that was found before any of it
// runs.
func botPreRun(cmd *cobra.Command, args []string) error {
	path := commandPath(cmd)
	first, _, _ := strings.Cut(path, " ")
	if first == "version" || first == "help" {
		return nil
	}

	personal, err := personalProfileActive()
	if err != nil {
		cmd.SilenceUsage = true
		return err
	}

	// A council turn may not manage the bot, whatever flags come first: cobra has already found the
	// command, so the check is on its path, not on the first argument.
	if inCouncilTurn() {
		if botTurnRefused[first] {
			cmd.SilenceUsage = true
			return newErr(codeUsage, "%q is not from inside a council turn: it manages this bot, and it is the person's step.", "tnctl "+path)
		}
	}

	if personal {
		if direct, _, _, _ := directBotEnabled(); direct {
			cmd.SilenceUsage = true
			return usageErr("--as me is only for shared desktop terminals, not direct bot mode")
		}
		if cmd.Flags().Changed("config") {
			cmd.SilenceUsage = true
			return usageErr("--as me uses ~/.config/tnctl/personal.yaml; --config cannot be combined with it")
		}
		if first != "login" || (!loginPersonal && strings.TrimSpace(os.Getenv(envBotRelay)) == "") {
			p, err := personalConfigPath()
			if err != nil {
				return err
			}
			if _, err := os.Stat(p); err != nil {
				cmd.SilenceUsage = true
				return newErr(codeAuth, "no personal login found at %s: run \"tnctl login --personal\" first", p)
			}
		}
		return nil
	}

	// Without its teamspace a bot cannot use the fleet, and botMode says so when a command asks for
	// it; commands that need no fleet (version, help) still work.
	on, _, ns, keyFile := botEnabled()
	if !on {
		return nil
	}
	isRelay := keyFile == ""

	// In relay mode, `tnctl login --personal` is the explicit opt-in path (decision D2); plain
	// `tnctl login` explains how to opt in and stops.
	if isRelay && first == "login" {
		if loginPersonal {
			if cmd.Flags().Changed("config") {
				cmd.SilenceUsage = true
				return usageErr("tnctl login --personal writes ~/.config/tnctl/personal.yaml; --config is not used")
			}
			return nil
		}
		cmd.SilenceUsage = true
		return newErr(codeAuth, "this terminal uses the TeknoirBot relay by default. To store an opt-in personal login (used only with --as me or TNCTL_PROFILE=me), run: tnctl login --personal")
	}

	// --domain and --config point a person's tnctl at a platform; a bot has $TEKNOIRBOT_API or $TEKNOIRBOT_RELAY.
	if cmd.Flags().Changed("domain") || cmd.Flags().Changed("config") {
		if isRelay {
			return usageErr("bot mode uses $TEKNOIRBOT_RELAY; --domain and --config are not used")
		}
		return usageErr("bot mode uses $TEKNOIRBOT_API; --domain and --config are not used")
	}
	if ns != "" {
		if err := checkBotNamespace(ns); err != nil {
			return err
		}
	}
	// cobra hands the subcommand's own arguments, or all of them when the command parses no flags.
	if len(args) == 0 {
		args = cmd.Flags().Args()
	}
	if path != "" && (botRefused[first] || (first == "ns" && len(args) > 0)) {
		// The refusal is the whole answer: no usage text after it.
		cmd.SilenceUsage = true
		return botRefusedError(path)
	}
	// "tnctl wg" holds one command a bot may run: wg status, through the device check. The rest
	// (init, peer, enroll, …) open tunnels no grant covers. "tnctl wg-proxy" is a bot's own child,
	// started by ssh with a device grant in its environment; run by hand it has none.
	if first == "wg" && path != "wg status" {
		cmd.SilenceUsage = true
		return botRefusedError(first)
	}
	if first == "wg-proxy" {
		if strings.TrimSpace(os.Getenv(envBotDeviceGrant)) == "" {
			cmd.SilenceUsage = true
			return newErr(codeAuth, "tnctl wg-proxy needs a device grant in bot mode; tnctl starts it itself from a device command")
		}
	}
	// "tnctl ansible-inventory" is the inventory shim a bot's ansible run starts: it reads only the
	// run's inventory file, and only with the run's device grant.
	if first == "ansible-inventory" {
		if strings.TrimSpace(os.Getenv(envBotDeviceGrant)) == "" {
			cmd.SilenceUsage = true
			return newErr(codeAuth, "tnctl ansible-inventory needs a device grant in bot mode; tnctl starts it itself from a device command")
		}
	}
	// A bot runs "tnctl council serve" only in direct key mode (the council container itself), and
	// nothing else of the council: the group's own help is harmless, every other subcommand is a person's.
	if first == "council" && path != "council" && (isRelay || path != "council serve") {
		cmd.SilenceUsage = true
		return botRefusedCouncil(path)
	}
	// A bot does not manage routines either: the group's own help is harmless, every subcommand is
	// a person's.
	if first == "routine" && path != "routine" {
		cmd.SilenceUsage = true
		return botRefusedRoutine(path)
	}
	return nil
}

// commandPath is the command names below the root ("wg status"), without arguments.
func commandPath(cmd *cobra.Command) string {
	var names []string
	for c := cmd; c != nil && c.Parent() != nil; c = c.Parent() {
		name, _, _ := strings.Cut(c.Name(), " ")
		names = append([]string{name}, names...)
	}
	return strings.Join(names, " ")
}
