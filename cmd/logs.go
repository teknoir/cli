package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/teknoir/cli/pkg/api"
)

type logsFlags struct {
	container     string
	follow        bool
	tail          int
	since         string
	previous      bool
	allContainers bool
	// forDur stops a follow after this long. In bot mode a follow needs it (at most 2m): a bot
	// does not sit in an endless stream.
	forDur time.Duration
}

func newLogsCmd(e *cliEnv) *cobra.Command {
	var f logsFlags
	c := &cobra.Command{
		SilenceUsage: true,
		Use:          "logs <target> <resource|pod> [-c container] [-f] [--tail N]",
		Short:        "Show the logs of a workload on a robot (k3s kubectl logs as root, over WireGuard)",
		Long: `Show the logs of a workload on a robot. <resource> is a Deployment, StatefulSet, DaemonSet, Job
or Pod of the robot's configuration (Kind/namespace/name, Kind/name or a unique name), or a HelmChart:
then the logs of the release's workload. Anything that is not in the configuration is taken as the
name of a pod on the robot.

The last 200 lines are shown (--tail -1 for all). -f follows until you stop it. Needs the robot's
WireGuard tunnel; the exit status is kubectl's. kubectl runs as root through sudo; when sudo asks
for the login user's password, tnctl answers with the one the platform holds (see: tnctl exec --help).`,
		Example: `  tnctl logs vision-station-01 HelmChart/default/notebook --tail 50
  tnctl logs vision-station-01 Deployment/default/whoami -f
  tnctl logs vision-station-01 notebook-77f875b6c-45s8v -c notebook --previous`,
		Args: argsRange(2, 2, "logs needs a robot or device name and a resource or pod"),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return e.runLogs(cmd, args[0], args[1], &f)
		},
	}
	c.Flags().StringVarP(&f.container, "container", "c", "", "container name")
	c.Flags().BoolVarP(&f.follow, "follow", "f", false, "follow the log")
	c.Flags().IntVar(&f.tail, "tail", 200, "lines to show from the end (-1 for all)")
	c.Flags().StringVar(&f.since, "since", "", "only logs newer than this, for example 10m")
	c.Flags().BoolVar(&f.previous, "previous", false, "logs of the previous container instance")
	c.Flags().BoolVar(&f.allContainers, "all-containers", false, "logs of all containers")
	c.Flags().DurationVar(&f.forDur, "for", 0, "stop following after this long (a TeknoirBot's -f needs it; at most 2m)")
	return c
}

// logTarget is what to pass to kubectl logs.
type logTarget struct{ ns, ref string }

func (e *cliEnv) runLogs(cmd *cobra.Command, target, arg string, f *logsFlags) error {
	if f.since != "" && !durationArg.MatchString(f.since) {
		return usageErr("--since %q: use a duration like 30s, 10m or 2h", f.since)
	}
	if f.container != "" && !k8sName.MatchString(f.container) {
		return usageErr("--container %q is not a container name", f.container)
	}
	botOn, _, _, _ := botEnabled()
	if botOn {
		if err := deviceOutsideTurn(); err != nil {
			return err
		}
		sweepBotTmpDirs()
		if f.follow && f.forDur <= 0 {
			return usageErr("following logs with a TeknoirBot needs --for (at most 2m): follow with --for 1m, or read --tail N")
		}
		if f.forDur < 0 || f.forDur > 2*time.Minute {
			return usageErr("--for is at most 2m")
		}
	}
	fl, domain, ns, err := e.targetClient()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	// Connecting and looking up the target use the device key from a temporary directory: a
	// signal must return through the cleanup. Streaming forwards signals to the command instead.
	sctx, stop := signalContext(ctx)
	defer stop()
	view, _, err := fl.ConfigTarget(sctx, target)
	if err != nil {
		return classify(err)
	}
	device := view.Target.Device
	stream := func(sctx context.Context, stdout, stderr io.Writer) error {
		ex, err := e.newExec(sctx, domain, ns, device)
		if err != nil {
			return classify(err)
		}
		defer ex.Close()

		lt, err := resolveLogTarget(sctx, ex, view, arg)
		if err != nil {
			var ce *cliError
			if errors.As(err, &ce) {
				// A mapped refusal (the ssh side channel said why) or a usage answer: its own exit.
				return err
			}
			if isRootError(err) {
				return classify(fmt.Errorf("cannot read the logs on %s: %w", device, err))
			}
			return err
		}
		line := kubectlOnDevice + " -n " + shq(lt.ns) + " logs " + shq(lt.ref)
		if f.container != "" {
			line += " -c " + shq(f.container)
		}
		if f.allContainers {
			line += " --all-containers"
		}
		if f.follow {
			line += " -f"
		}
		if f.previous {
			line += " --previous"
		}
		if f.since != "" {
			line += " --since=" + shq(f.since)
		}
		line += " --tail=" + strconv.Itoa(f.tail)
		runCtx := ctx
		if f.follow && f.forDur > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(ctx, f.forDur)
			defer cancel()
		}
		var streamed *byteCounter
		if f.follow && f.forDur > 0 {
			streamed = &byteCounter{w: stdout}
			stdout = streamed
		}
		code, err := ex.StreamRoot(runCtx, line, nil, stdout, stderr)
		if f.follow && deadlineExceeded(runCtx, ctx) {
			// --for ended the follow. Lines that came are a successful follow (the killed ssh's -1 is
			// not an answer about the device); not one line is a follow that showed nothing, and a
			// device that never answered must not look like one that had nothing to say.
			if streamed != nil && streamed.n == 0 {
				return newErr(codeError, "no log line arrived within --for %s (the device may be unreachable; see: tnctl wg status %s)", f.forDur, device)
			}
			return nil
		}
		if err != nil {
			var ce *cliError
			if errors.As(err, &ce) {
				// The ssh side channel's mapped refusal is the answer, not a transport error.
				return err
			}
			return classify(fmt.Errorf("cannot read the logs on %s: %w", device, err))
		}
		if code == sshConnectFailed {
			if berr := sshFailedBot(ex); berr != nil {
				return berr
			}
			return newErr(codeError, "ssh could not reach %s over WireGuard (see: tnctl wg status %s)", device, device)
		}
		if code != 0 {
			return &exitError{code: code}
		}
		return nil
	}
	if botOn {
		seconds := 120
		if f.forDur > 0 {
			seconds = deviceSeconds(f.forDur)
		}
		req := newDeviceCheckRequest("logs", []string{device}, true, logsDescriptor(target, arg, f, cmd.Flags().Changed("tail")), seconds)
		tail := &tailWriter{}
		out := io.MultiWriter(cmd.OutOrStdout(), tail)
		errOut := io.MultiWriter(cmd.ErrOrStderr(), tail)
		return runDeviceChecked(sctx, fl, req, func(grant string) error {
			return stream(withDeviceGrant(sctx, grant), out, errOut)
		}, tail)
	}
	return stream(sctx, cmd.OutOrStdout(), cmd.ErrOrStderr())
}

// byteCounter counts the bytes written through it.
type byteCounter struct {
	w io.Writer
	n int64
}

func (c *byteCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// logsDescriptor is the canonical command a logs check carries (contract 1.3): the target and the
// resource as typed, then only the flags that were set, in the documented order.
func logsDescriptor(target, arg string, f *logsFlags, tailSet bool) string {
	d := "tnctl logs " + shq(target) + " " + shq(arg)
	if f.container != "" {
		d += " -c " + shq(f.container)
	}
	if f.allContainers {
		d += " --all-containers"
	}
	if f.previous {
		d += " --previous"
	}
	if f.since != "" {
		d += " --since " + shq(f.since)
	}
	if tailSet {
		d += " --tail " + strconv.Itoa(f.tail)
	}
	if f.follow {
		d += " -f"
	}
	return d
}

// resolveLogTarget turns the argument into a kubectl logs reference.
func resolveLogTarget(ctx context.Context, ex deviceExec, view *api.ConfigTargetView, arg string) (logTarget, error) {
	id, rerr := resolveResourceArg(arg, knownIDs(view))
	known := false
	for _, k := range knownIDs(view) {
		if k == id {
			known = true
		}
	}
	var ce *cliError
	if errors.As(rerr, &ce) && ce.code == codeUsage {
		return logTarget{}, rerr // ambiguous or malformed
	}
	if rerr == nil && known {
		kind, ns, name, err := checkID(id)
		if err != nil {
			return logTarget{}, err
		}
		switch kind {
		case "Deployment", "StatefulSet", "DaemonSet", "Job", "Pod":
			return logTarget{ns, kubectlResource(kind) + "/" + name}, nil
		case "CronJob":
			return logTarget{}, usageErr("a CronJob has no logs of its own: name the pod of one of its Jobs")
		case "HelmChart":
			return helmLogTarget(ctx, ex, view, ns, name)
		}
		return logTarget{}, usageErr("%s has no logs", id)
	}
	if strings.Contains(arg, "/") || !k8sName.MatchString(arg) {
		if rerr != nil {
			return logTarget{}, rerr
		}
		return logTarget{}, newErr(codeNotFound, "no resource %q on this target", arg)
	}
	return podLogTarget(ctx, ex, view.Target.Device, arg)
}

func helmLogTarget(ctx context.Context, ex deviceExec, view *api.ConfigTargetView, ns, name string) (logTarget, error) {
	targetNS := ns
	for _, r := range view.Configuration.Effective {
		if r.Kind == "HelmChart" && r.Name == name && r.Namespace == ns && r.Chart != nil && r.Chart.TargetNamespace != "" {
			targetNS = r.Chart.TargetNamespace
		}
	}
	res, err := rootProbe(ctx, ex, helmProbeScript(ns, name, targetNS, true))
	if err != nil {
		return logTarget{}, err
	}
	snap := parseHelmSnapshot(res.Stdout)
	wls := releaseWorkloads(snap.workloads, name)
	switch len(wls) {
	case 0:
		return logTarget{}, newErr(codeNotFound, "the release %s has no Deployment, StatefulSet or DaemonSet on the robot (is it installed yet?)", name)
	case 1:
		return logTarget{targetNS, kubectlResource(digStr(wls[0], "kind")) + "/" + digStr(wls[0], "metadata", "name")}, nil
	}
	var names []string
	for _, w := range wls {
		names = append(names, digStr(w, "kind")+"/"+targetNS+"/"+digStr(w, "metadata", "name"))
	}
	return logTarget{}, usageErr("the release %s has several workloads (%s): name one of them", name, strings.Join(names, ", "))
}

func podLogTarget(ctx context.Context, ex deviceExec, device, name string) (logTarget, error) {
	res, err := rootProbe(ctx, ex, kubectlOnDevice+" get pods -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name --no-headers 2>&1; true")
	if err != nil {
		return logTarget{}, err
	}
	var exact, prefix []logTarget
	for _, l := range strings.Split(res.Stdout, "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		switch {
		case f[1] == name:
			exact = append(exact, logTarget{f[0], "pod/" + f[1]})
		case strings.HasPrefix(f[1], name):
			prefix = append(prefix, logTarget{f[0], "pod/" + f[1]})
		}
	}
	cands := exact
	if len(cands) == 0 {
		cands = prefix
	}
	switch len(cands) {
	case 0:
		return logTarget{}, newErr(codeNotFound, "no resource or pod called %q on the robot", name)
	case 1:
		return cands[0], nil
	}
	var names []string
	for _, c := range cands {
		names = append(names, c.ns+"/"+strings.TrimPrefix(c.ref, "pod/"))
	}
	return logTarget{}, usageErr("%q matches several pods: %s", name, strings.Join(names, ", "))
}

func init() { rootCmd.AddCommand(newLogsCmd(defaultEnv)) }

var durationArg = regexp.MustCompile(`^[0-9]+(ms|s|m|h)$`)
