package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/teknoir/cli/agentkit"
	"github.com/teknoir/cli/pkg/council"
	"github.com/teknoir/cli/pkg/council/coder"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
	"github.com/teknoir/cli/pkg/council/relay"
	"github.com/teknoir/cli/pkg/council/tools"
	"github.com/teknoir/cli/pkg/desktop"
)

// councilWorkDir is where the Coder works by default.
const councilWorkDir = "/work"

// newCouncilCmd is "tnctl council": a person's commands for a TeknoirBot's council, and the daemon the
// bot itself runs.
func newCouncilCmd(e *cliEnv) *cobra.Command {
	c := &cobra.Command{
		Use:          "council",
		Short:        "Read and change a TeknoirBot's council: its members and councils",
		SilenceUsage: true,
		Long: `A council is the set of members that answers a chat with a TeknoirBot: a lead (the Captain)
plans each turn, members each do one job, and a reviewer (the Critic, or Skeptic), when the
council has one, checks the members' reports when the turn needs it, not on every turn.

  tnctl council role list|get|export   the members a bot's councils can use
  tnctl council role new|archive       make a member from its job in words, or archive one
  tnctl council roster list|get|use    a bot's councils, one council's members, the default
  tnctl council roster add|remove      change a council's members (--as saves a copy)
  tnctl council roster delete          delete one of the bot's own councils
  tnctl council apply -f <file>        apply members and councils from YAML (an export, edited)

These are a person's commands: a TeknoirBot cannot run them (it runs only tnctl council serve,
inside its computer).`,
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
		Args: councilGroupArgs,
	}
	c.AddCommand(newCouncilServeCmd(e), newCouncilRoleCmd(e), newCouncilApplyCmd(e), newCouncilRosterCmd(e), newCouncilHostAgentCmd(e), newCouncilImageImporterCmd(e))
	return c
}

// newCouncilServeCmd is "tnctl council serve": the council daemon.
func newCouncilServeCmd(e *cliEnv) *cobra.Command {
	var maxTurns int
	var workDir string
	var kitDir string
	var relayAddr string
	var mqttRelayAddr string
	var deskSock string
	cmd := &cobra.Command{
		Use:          "serve",
		Short:        "Take chat turns from the platform and answer them",
		Args:         cobra.NoArgs,
		Hidden:       true,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxTurns < 1 || maxTurns > 2 {
				return usageErr("--max-turns must be 1 or 2")
			}
			on, apiBase, ns, keyFile, err := botMode()
			if err != nil {
				return err
			}
			if !on || keyFile == "" {
				return usageErr("tnctl council serve runs only inside a TeknoirBot")
			}
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			return serveCouncil(ctx, e, cmd, apiBase, ns, keyFile, maxTurns, workDir, kitDir, relayAddr, mqttRelayAddr, deskSock)
		},
	}
	cmd.Flags().IntVar(&maxTurns, "max-turns", 2, "how many turns to run at once: 1 or 2")
	cmd.Flags().StringVar(&workDir, "work-dir", councilWorkDir, "the directory the Coder works in")
	cmd.Flags().StringVar(&kitDir, "kit-dir", council.DefaultKitDir, "the directory the agent kit's guides are installed in")
	cmd.Flags().StringVar(&relayAddr, "relay", "", "loopback address for the desktop relay (e.g. 127.0.0.1:8091)")
	cmd.Flags().StringVar(&mqttRelayAddr, "mqtt-relay", os.Getenv("TEKNOIRBOT_MQTT_RELAY_ADDR"), "TCP address for the read-only apps MQTT stream relay (e.g. 0.0.0.0:8092)")
	cmd.Flags().StringVar(&deskSock, "desk", os.Getenv("TEKNOIRBOT_DESK"), "Unix socket path of the shared desktop desk agent (e.g. /run/teknoir-council/desk.sock)")
	_ = cmd.Flags().MarkHidden("kit-dir")
	return cmd
}

// deskReadyWait is how long serveCouncil waits at startup for the sibling desktop container's
// desk agent socket to answer GET /v1/info before starting non-desktop polls with a background watch.
const (
	deskReadyWait      = 15 * time.Second
	deskReadyPollEvery = 250 * time.Millisecond
	deskWatchPollEvery = 2 * time.Second
)

// serveCouncil builds the council's clients and serves until ctx ends.
func serveCouncil(ctx context.Context, e *cliEnv, cmd *cobra.Command, apiBase, ns, keyFile string, maxTurns int, workDir, kitDir, relayAddr, mqttRelayAddr, deskSock string) error {
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "council: "+format+"\n", args...)
	}
	deskSock = strings.TrimSpace(deskSock)
	if deskSock != "" {
		// In shared-desktop mode council runs as uid 1001 and shares /work with uid 1000 via
		// group 1000 + setgid: unmask group rwX so new chat dirs and files are readable by OpenCode.
		setSharedUmask()
	}
	ctx, cancelCouncil := context.WithCancel(ctx)
	defer cancelCouncil()
	var relayTokens *relay.TokenStore
	var relayURL string
	var relayErrCh chan error
	if strings.TrimSpace(relayAddr) != "" {
		relaySrv, err := relay.New(relay.Config{
			APIBase: apiBase,
			KeyFile: keyFile,
			Logf:    logf,
		})
		if err != nil {
			return classify(err)
		}
		// Bind synchronously before serving turns: if a squatter holds the port or the address is
		// not loopback, refuse to start.
		ln, err := relay.ListenLoopback(relayAddr)
		if err != nil {
			return fmt.Errorf("council relay: %w", err)
		}
		relayTokens = relaySrv.Tokens()
		relayURL = "http://" + ln.Addr().String()
		relayErrCh = make(chan error, 1)
		logf("relay listening on %s", ln.Addr().String())
		go func() {
			if err := relaySrv.Serve(ln); err != nil {
				logf("relay stopped unexpectedly: %v", err)
				relayErrCh <- err
				cancelCouncil()
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = relaySrv.Shutdown(shutCtx)
		}()
	}
	var mqttRelayErrCh chan error
	if addr := strings.TrimSpace(mqttRelayAddr); addr != "" {
		mqttSrv, err := relay.NewMQTT(relay.MQTTConfig{
			APIBase:   apiBase,
			KeyFile:   keyFile,
			Namespace: ns,
			Logf:      logf,
		})
		if err != nil {
			return classify(err)
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("council mqtt relay: %w", err)
		}
		mqttRelayErrCh = make(chan error, 1)
		logf("mqtt relay listening on %s", ln.Addr().String())
		go func() {
			if err := mqttSrv.Serve(ln); err != nil {
				logf("mqtt relay stopped unexpectedly: %v", err)
				mqttRelayErrCh <- err
				cancelCouncil()
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mqttSrv.Shutdown(shutCtx)
		}()
	}
	h, err := hub.New(apiBase, keyFile, Version, nil)
	if err != nil {
		return classify(err)
	}
	m, err := model.New(model.Config{APIBase: apiBase, KeyFile: keyFile, Version: Version})
	if err != nil {
		return classify(err)
	}
	// The council cuts results itself, at 16 KiB with a reference for the rest: this server must not
	// cut in front of it, or a whole answer reaches the council as a wrapper cut twice, with counts
	// that disagree. Its captures are its own, and go with the session. In shared-desktop mode,
	// keep captures in council-private TempDir rather than /work shared with uid 1000.
	capturesDir := filepath.Join(workDir, "captures")
	if deskSock != "" {
		capturesDir = filepath.Join(os.TempDir(), "tnctl-council-captures")
	}
	captures := newCouncilCaptureStore(capturesDir)
	defer captures.removeAll()
	ts, err := tools.New(ctx, newMCPServerOpts(e, mcpCouncilOptions(captures)))
	if err != nil {
		return err
	}
	defer func() { _ = ts.Close() }()

	var deskClient *desktop.Client
	var coderDesk coder.DeskExecutor
	var councilDesk council.Desk
	if deskSock != "" {
		deskClient = desktop.NewClient(deskSock)
		coderDesk = deskClient
		councilDesk = deskClient
	}

	runner := coder.New(coder.Config{
		WorkRoot:    workDir,
		Home:        coderHomeDir(workDir, deskSock),
		Desk:        coderDesk,
		RelayTokens: relayTokens,
		RelayURL:    relayURL,
		Logf:        logf,
	})
	whoami := func(ctx context.Context) (string, json.RawMessage, error) {
		who, raw, err := botFleet(apiBase, ns, keyFile).BotWhoami(ctx)
		if err != nil {
			return "", nil, err
		}
		return who.Bot.Access, raw, nil
	}
	d, err := council.New(council.Config{
		Hub:            council.HubOf(h),
		Model:          m,
		Tools:          ts,
		Coder:          runner,
		Whoami:         whoami,
		Skills:         council.KitFS(kitDir),
		WorkRoot:       workDir,
		KeyFile:        keyFile,
		RelayTokens:    relayTokens,
		RelayURL:       relayURL,
		Desk:           councilDesk,
		MQTTRelay:      strings.TrimSpace(mqttRelayAddr) != "",
		MaxTurns:       maxTurns,
		Logf:           logf,
		ResolveCommand: resolveTnctlCommand,
	})
	if err != nil {
		return err
	}
	// In shared-desktop mode the council container can come up a second before the desktop
	// container creates desk.sock. Wait briefly for GET /v1/info so the first K1 advertises the
	// desktop feature; if still coming up, start without it and promote caps once ready.
	desktopReady := false
	if deskClient != nil {
		if info, ok := waitDeskReady(ctx, deskClient, deskReadyWait, deskReadyPollEvery); ok {
			desktopReady = true
			logf("desktop ready (%dx%d xi2=%v composite=%v)", info.Width, info.Height, info.XI2, info.Composite)
		} else if ctx.Err() == nil {
			logf("desk agent at %s not ready after %s; starting without desktop feature and watching in background", deskSock, deskReadyWait)
		}
	}
	// The platform checks a turn's council against what this computer can do before it queues the
	// turn. A bot that cannot announce its capabilities runs the Standard council, as it does today.
	if err := h.SetCaps(councilCaps(ts, d, desktopReady)); err != nil {
		logf("caps not sent: %v", err)
	}
	if deskClient != nil && !desktopReady && ctx.Err() == nil {
		go func() {
			ticker := time.NewTicker(deskWatchPollEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					ictx, cancel := context.WithTimeout(ctx, 3*time.Second)
					info, err := deskClient.Info(ictx)
					cancel()
					if err != nil {
						continue
					}
					if err := h.SetCaps(councilCaps(ts, d, true)); err != nil {
						logf("caps update failed: %v", err)
						return
					}
					logf("desktop ready (%dx%d xi2=%v composite=%v)", info.Width, info.Height, info.XI2, info.Composite)
					return
				}
			}
		}()
	}
	err = d.Serve(ctx)
	if relayErrCh != nil {
		select {
		case rerr := <-relayErrCh:
			if err == nil {
				return fmt.Errorf("council relay stopped: %w", rerr)
			}
		default:
		}
	}
	if mqttRelayErrCh != nil {
		select {
		case merr := <-mqttRelayErrCh:
			if err == nil {
				return fmt.Errorf("council mqtt relay stopped: %w", merr)
			}
		default:
		}
	}
	if err != nil {
		return classify(err)
	}
	return nil
}

// waitDeskReady polls GET /v1/info until it succeeds, wait elapses, or ctx ends.
func waitDeskReady(ctx context.Context, client *desktop.Client, wait, every time.Duration) (desktop.Info, bool) {
	deadline := time.Now().Add(wait)
	for {
		ictx, cancel := context.WithTimeout(ctx, 2*time.Second)
		info, err := client.Info(ictx)
		cancel()
		if err == nil {
			return info, true
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return desktop.Info{}, false
		}
		timer := time.NewTimer(every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return desktop.Info{}, false
		case <-timer.C:
		}
	}
}

// councilCaps is what this computer announces on every K1: the tools its MCP server offers, the
// act tools it runs itself, the guides its own book carries, the kit it installed, and optional
// features supported by this daemon. Shared desktop tools and the "desktop" feature are announced
// only after a live desk agent has answered GET /v1/info.
func councilCaps(ts *tools.Set, d *council.Daemon, desktopReady bool) hub.Caps {
	toolNames := append(ts.Names(tools.LevelCreator), council.ActToolNames()...)
	features := []string{"files", "opus"}
	if desktopReady {
		toolNames = append(toolNames, council.SharedDesktopToolNames()...)
		features = append(features, "desktop")
	}
	return hub.Caps{
		Proto:    2,
		Kit:      agentkit.Version,
		Tools:    toolNames,
		Skills:   d.SkillNames(),
		Features: features,
	}
}

// coderHomeDir returns the Home directory for the Coder's daemon-side session store.
// In shared-desktop mode the daemon (uid 1001) keeps its own private directory under
// workDir/.council so it never collides with migrated uid-1000 /work/home permissions,
// stale two-pod OpenCode session IDs, or uid-1000 /work/.coder/opencode directories.
func coderHomeDir(workDir, deskSock string) string {
	if deskSock != "" {
		return filepath.Join(workDir, ".council")
	}
	return filepath.Join(workDir, "home")
}

// resolveTnctlCommand is the command path tnctl's own root finds for an argument list, without the
// flags: the council's run_tnctl needs to know which command it runs whatever flags come first.
func resolveTnctlCommand(args []string) ([]string, error) {
	c, _, err := rootCmd.Find(args)
	if err != nil {
		return nil, err
	}
	var path []string
	for x := c; x != nil && x.Parent() != nil; x = x.Parent() {
		name, _, _ := strings.Cut(x.Name(), " ")
		path = append([]string{name}, path...)
	}
	if len(path) == 0 {
		return nil, fmt.Errorf("unknown tnctl command")
	}
	return path, nil
}

func init() { rootCmd.AddCommand(newCouncilCmd(defaultEnv)) }

// newCouncilCaptureStore is the council daemon's capture store over dir. Only this daemon uses the
// dir, so whatever an earlier process left there can never be read again: it is swept whatever its
// age.
func newCouncilCaptureStore(dir string) *mcpCaptureStore {
	s := newCaptureStore(dir)
	s.sweepAll()
	return s
}

// mcpCouncilOptions are the options of the council's MCP server. The council cuts results itself,
// at 16 KiB with a reference for the rest, so the server does not cut in front of it (MaxResult),
// and its mqtt_read pages, spilled indexes and inline mqtt_get_sample answers are sized to fit
// under that cut (PageEscapedMax and IndexMax, 14 KiB each).
func mcpCouncilOptions(captures *mcpCaptureStore) mcpServerOptions {
	return mcpServerOptions{MaxResult: mcpCouncilMaxResult, Captures: captures, PageEscapedMax: 14 << 10, IndexMax: 14 << 10}
}
