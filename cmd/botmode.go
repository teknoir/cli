package cmd

import (
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/pkg/api"
)

// Environment variables of bot mode. Bot mode is on when both of the first two are set: the computer
// runs a TeknoirBot, whose AI agent uses tnctl with the bot's own key instead of a user's login.
const (
	envBotKeyFile   = "TNCTL_BOT_KEY_FILE"
	envBotAPI       = "TEKNOIRBOT_API"
	envBotNamespace = "TEKNOIRBOT_NAMESPACE"
	envBotName      = "TEKNOIRBOT_NAME"
	envBotDomain    = "TEKNOIR_DOMAIN"
	// envBotTurn and envBotClaim are set only inside a council turn: what runs there may not
	// manage the bot itself.
	envBotTurn  = "TEKNOIRBOT_TURN"
	envBotClaim = "TEKNOIRBOT_CLAIM"
)

// botEnabled reports whether this tnctl runs in bot mode, and its settings: the bot API's base, the
// bot's teamspace and the file the bot's key is read from. Bot mode is on when both the bot API and
// the key file are configured; the teamspace is then required (botMode checks it).
func botEnabled() (on bool, apiBase, ns, keyFile string) {
	apiBase = strings.TrimRight(strings.TrimSpace(os.Getenv(envBotAPI)), "/")
	keyFile = strings.TrimSpace(os.Getenv(envBotKeyFile))
	ns = strings.TrimSpace(os.Getenv(envBotNamespace))
	return apiBase != "" && keyFile != "", apiBase, ns, keyFile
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

// botFleet is the fleet client of a bot: the bot API's fleet routes for the bot's own teamspace,
// authenticated with the bot's key. It reads no login and no config file.
func botFleet(apiBase, ns, keyFile string) *api.Fleet {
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

// botNoDeviceShell is the refusal of a device shell in bot mode: --wait=applied and --wait=ready need
// one, --wait=published does not. flag is the flag the level came from (--wait, or --for of config
// wait) and is named in the message; level is the wait mode the caller knows, "" when it has none.
func botNoDeviceShell(flag string, level waitLevel) error {
	if level == "" {
		return newErr(codeAuth, "a TeknoirBot cannot run commands on devices: %s=applied and %s=ready need a device shell; use %s=published", flag, flag, flag)
	}
	return newErr(codeAuth, "a TeknoirBot cannot run commands on devices: %s=%s needs a device shell; use %s=published", flag, level, flag)
}

// botRefused are the commands a TeknoirBot may not run, matched on the command path ("wg status") and
// every path below it. They open tunnels, hold device logins or change what this computer is.
var botRefused = map[string]bool{
	"login":             true,
	"ssh":               true,
	"exec":              true,
	"logs":              true,
	"port-forward":      true,
	"socks-proxy":       true,
	"wg":                true,
	"wg-proxy":          true,
	"ansible":           true,
	"ansible-playbook":  true,
	"ansible-inventory": true,
	"bootstrap":         true,
	"add":               true,
	"domain":            true,
	"chat":              true,
}

// botRefusedText is the refusal's own text, for the commands whose reason is not a tunnel or a device
// login. Every other refused command gets botRefusedError's.
var botRefusedText = map[string]string{
	"chat": `"tnctl chat" is not available to a TeknoirBot: a bot does not use the person chat.`,
}

// botRefusedError is the refusal of such a command: exit code 6, the same as "not allowed". The
// text is looked up by the command's first word, so "chat threads" gets chat's.
func botRefusedError(path string) error {
	first, _, _ := strings.Cut(path, " ")
	if text, ok := botRefusedText[first]; ok {
		return newErr(codeAuth, "%s", text)
	}
	return newErr(codeAuth, "%q is not available to a TeknoirBot: it cannot open tunnels or hold device logins. For logs use \"tnctl inspect logs\".", "tnctl "+path)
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

// inCouncilTurn reports whether this tnctl runs inside a council turn: the daemon set the turn and
// the claim.
func inCouncilTurn() bool {
	return strings.TrimSpace(os.Getenv(envBotTurn)) != "" || strings.TrimSpace(os.Getenv(envBotClaim)) != ""
}

// botPreRun refuses, in bot mode, the commands of botRefused, "ns" with an argument, every council
// command but the group's help and "council serve", and every routine command
// but the group's help.
// It runs as rootCmd's PersistentPreRunE, so it sees the command that was found before any of it
// runs.
func botPreRun(cmd *cobra.Command, args []string) error {
	// A council turn may not manage the bot, whatever flags come first: cobra has already found the
	// command, so the check is on its path, not on the first argument.
	if inCouncilTurn() {
		path := commandPath(cmd)
		first, _, _ := strings.Cut(path, " ")
		if botTurnRefused[first] {
			cmd.SilenceUsage = true
			return newErr(codeUsage, "%q is not from inside a council turn: it manages this bot, and it is the person's step.", "tnctl "+path)
		}
	}
	// Without its teamspace a bot cannot use the fleet, and botMode says so when a command asks for
	// it; commands that need no fleet (version, help) still work.
	on, _, ns, _ := botEnabled()
	if !on {
		return nil
	}
	// --domain and --config point a person's tnctl at a platform; a bot has $TEKNOIRBOT_API and its key.
	if cmd.Flags().Changed("domain") || cmd.Flags().Changed("config") {
		return usageErr("bot mode uses $TEKNOIRBOT_API; --domain and --config are not used")
	}
	if ns != "" {
		if err := checkBotNamespace(ns); err != nil {
			return err
		}
	}
	path := commandPath(cmd)
	// cobra hands the subcommand's own arguments, or all of them when the command parses no flags.
	if len(args) == 0 {
		args = cmd.Flags().Args()
	}
	first, _, _ := strings.Cut(path, " ")
	if path != "" && (botRefused[first] || (first == "ns" && len(args) > 0)) {
		// The refusal is the whole answer: no usage text after it.
		cmd.SilenceUsage = true
		return botRefusedError(path)
	}
	// A bot runs "tnctl council serve" and nothing else of the council (the host agent runs without a
	// key, so never in bot mode): the group's own help is harmless, every other subcommand is a person's.
	if first == "council" && path != "council" && path != "council serve" {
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
