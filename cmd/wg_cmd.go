package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/teknoir/cli/pkg/api"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
)

var (
	wgStatusNoP2P      bool
	wgStatusTURNServer string
	wgStatusHubURL     string
)

// hubSettings resolves the hub URL and TURN override from flags, environment
// and the logged-in domain.
func hubSettings(flagHub, flagTURN, domain string) (hub, turn string) {
	hub = resolveWGOption(flagHub, envWGHub, "")
	if hub == "" && domain != "" {
		hub = defaultHubURL(domain)
	}
	return hub, resolveWGOption(flagTURN, envWGTurnServer, "")
}

// fleetServices reads the device's published services (annotation ztna.teknoir.org/services) from
// the fleet API.
func fleetServices(ctx context.Context, fl *api.Fleet, dev string) ([]wgapi.ServiceSpec, error) {
	d, err := fl.Device(ctx, dev)
	if err != nil {
		return nil, classify(err)
	}
	return deviceServices(d)
}

// deviceServices are the services a device publishes. The platform parses the annotation; it
// flags one it cannot read.
func deviceServices(d *api.FleetDevice) ([]wgapi.ServiceSpec, error) {
	if d.ServicesInvalid {
		return nil, fmt.Errorf("the services annotation of the device is not valid")
	}
	return d.Services, nil
}

func runPortForwardWireGuard(cmd *cobra.Command, fl *api.Fleet, domain, ns, dev, service string, local int) error {
	hub, turn := hubSettings(pfWGHubURL, pfTURNServer, domain)
	o := wgForwardOptions{
		domain: domain, namespace: ns, device: dev, service: service, localPort: local,
		hubURL: hub, turnServer: turn, p2p: !pfNoP2P,
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), wgSignals()...)
	defer stop()
	web := func(c context.Context) bool {
		svcs, err := fleetServices(c, fl, dev)
		if err != nil {
			return false
		}
		for _, s := range svcs {
			if s.ID == service {
				return s.Web
			}
		}
		return false
	}
	if code := runWGPortForward(ctx, o, newWGCredential(domain), nil, web, os.Stdout, os.Stderr); code != wgExitOK {
		return &exitError{code: code}
	}
	return nil
}

var wgCmd = &cobra.Command{
	Use:   "wg",
	Short: "Inspect the WireGuard tunnel to devices",
	// Runnable, printing its help: a command that only has subcommands is not (cobra answers with
	// its help and runs no PersistentPreRunE), and bot mode must refuse "tnctl wg" itself.
	RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
}

var wgStatusCmd = &cobra.Command{
	Use:           "status [device]",
	Short:         "Show whether and how a device can be reached through WireGuard",
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		dev := device
		if len(args) > 0 {
			dev = args[0]
		}
		if dev == "" {
			return fmt.Errorf("a device is required: tnctl wg status <device>")
		}
		botOn, _, _, _ := botEnabled()
		if botOn {
			// A bot asks the platform for a grant first; the tunnel ticket then comes from the
			// platform for that grant, never from a login.
			if err := deviceOutsideTurn(); err != nil {
				return err
			}
			sweepBotTmpDirs()
		}
		fl, domain, ns, err := defaultEnv.targetClient()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), wgSignals()...)
		defer stop()
		lookup := func(c context.Context) ([]wgapi.ServiceSpec, error) { return fleetServices(c, fl, dev) }
		if botOn {
			return runBotWGStatus(ctx, fl, ns, dev, lookup)
		}
		hub, turn := hubSettings(wgStatusHubURL, wgStatusTURNServer, domain)
		o := wgStatusOptions{domain: domain, namespace: ns, device: dev, hubURL: hub, turnServer: turn, p2p: !wgStatusNoP2P}
		if code := runWGStatus(ctx, o, newWGCredential(domain), nil, lookup, os.Stdout, os.Stderr); code != wgExitOK {
			return &exitError{code: code}
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(wgCmd)
	wgCmd.AddCommand(wgStatusCmd)
	f := wgStatusCmd.Flags()
	f.BoolVar(&wgStatusNoP2P, "no-p2p", false, "skip the direct-path attempt")
	f.StringVar(&wgStatusTURNServer, "turn-server", "", "TURN server host:port overriding the hub's (env TNCTL_WG_TURN_SERVER)")
	f.StringVar(&wgStatusHubURL, "wg-hub-url", "", "WireGuard hub URL (default https://wg.<domain>, env TNCTL_WG_HUB)")
}

// runBotWGStatus is wg status for a TeknoirBot: the device check first (verb wg-status), then a
// hub session whose ticket comes from the platform for that grant. No plane B and no user login.
func runBotWGStatus(ctx context.Context, fl *api.Fleet, ns, dev string, lookup func(context.Context) ([]wgapi.ServiceSpec, error)) error {
	req := newDeviceCheckRequest("wg-status", []string{dev}, false, "", 60)
	var code int
	tail := &tailWriter{}
	out := io.MultiWriter(os.Stdout, tail)
	errOut := io.MultiWriter(os.Stderr, tail)
	err := runDeviceChecked(ctx, fl, req, func(grant string) error {
		cred := newBotWGCredential(fl, grant, dev, wgapi.ServiceSSHID)
		domain := botDomain()
		hub, turn := hubSettings("", "", domain)
		o := wgStatusOptions{domain: domain, namespace: ns, device: dev, hubURL: hub, turnServer: turn, p2p: false}
		fail := &wgFailure{}
		code = runWGStatusRecording(ctx, o, cred.credential, nil, lookup, out, errOut, fail)
		if code == wgExitOK {
			return nil
		}
		if fail.err == nil {
			return newErr(codeError, "device tunnels are not available right now; try again")
		}
		return botWGStatusError(fail.err, cred)
	}, tail)
	if err != nil {
		return err
	}
	if code != wgExitOK {
		return &exitError{code: code}
	}
	return nil
}

// botWGStatusError maps a failed bot session: the hub's answer, or the Backstage refusal that
// minted the ticket last saw (contract 5.3).
func botWGStatusError(err error, cred *botWGCredential) error {
	status, code, message, ok := refusalOf(err)
	if !ok {
		// The ticket route's own answer: the hub never saw it.
		status, code, message = cred.last()
		ok = status != 0 || code != ""
	}
	if ok {
		if code != reasonBotAccess {
			return deviceRefusal(status, code, message, cred.namespace, cred.device)
		}
		// The hub refused the session as "bot_access": the remembered Backstage answer says which.
		if st, c, msg := cred.last(); c != "" && c != reasonBotAccess {
			return deviceRefusal(st, c, msg, cred.namespace, cred.device)
		}
		return deviceRefusal(status, code, message, cred.namespace, cred.device)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newErr(codeTimeout, "the device tunnel did not come up in time; try again")
	}
	return newErr(codeError, "device tunnels are not available right now; try again")
}

// wgSignals are the signals that end a WireGuard command cleanly (closing its hub session): SIGINT,
// SIGTERM, and SIGHUP (the terminal closed) unless it is ignored, so that 'nohup tnctl port-forward'
// keeps running.
func wgSignals() []os.Signal {
	sigs := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}
