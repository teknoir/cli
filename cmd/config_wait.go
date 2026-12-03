package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/auth"
)

// waitLevel is how far --wait follows a change.
type waitLevel string

const (
	waitNone      waitLevel = ""
	waitPublished waitLevel = "published"
	waitApplied   waitLevel = "applied"
	waitReady     waitLevel = "ready"
)

// parseWaitLevel reads the value of --wait. A bare --wait is "ready".
func parseWaitLevel(s string) (waitLevel, error) { return parseWaitLevelFlag(s, "--wait", waitReady) }

// parseWaitLevelFlag is parseWaitLevel for the flag the level came from: bot mode names that flag in
// its refusal (config wait takes --for, the commands that write take --wait). bare is the level the
// flag means without a value (its NoOptDefVal), waitNone for a flag that needs a value.
func parseWaitLevelFlag(s, flag string, bare waitLevel) (waitLevel, error) {
	switch waitLevel(strings.ToLower(s)) {
	case waitNone, waitPublished:
		return waitLevel(strings.ToLower(s)), nil
	case waitApplied, waitReady:
		l := waitLevel(strings.ToLower(s))
		// applied and ready need a device shell, which in bot mode is a device command: refused
		// here, before anything is read or written, when this tnctl is not inside a council turn.
		if on, _, _, _ := botEnabled(); on && !deviceInTurn() {
			return l, deviceOutsideTurn()
		}
		return l, nil
	}
	hint := ""
	if bare != waitNone {
		hint = fmt.Sprintf(" (write %s=applied; a bare %s means %s)", flag, flag, bare)
	}
	return waitNone, usageErr("%s must be published, applied or ready, not %q%s", flag, s, hint)
}

const defaultWaitTimeout = 5 * time.Minute

// waitFlags are --wait and --timeout, shared by every command that writes.
type waitFlags struct {
	wait    string
	timeout time.Duration
	// bare is what --wait without a value means: ready, unless the command sets another level.
	bare waitLevel
}

func (f *waitFlags) add(c *cobra.Command) {
	c.Flags().StringVar(&f.wait, "wait", "", "wait until the change is published, applied or ready on the robot (a bare --wait means ready)")
	f.bare = waitReady
	c.Flags().Lookup("wait").NoOptDefVal = string(f.bare)
	c.Flags().DurationVar(&f.timeout, "timeout", defaultWaitTimeout, "how long --wait may take (exit code 4 when it runs out)")
}

func (f *waitFlags) level() (waitLevel, error) {
	bare := f.bare
	if bare == waitNone {
		bare = waitReady
	}
	l, err := parseWaitLevelFlag(f.wait, "--wait", bare)
	if err != nil {
		return l, err
	}
	// Only applied and ready carry their seconds to the device check (contract 1.3): a published
	// wait polls the platform alone, and has no bot cap.
	if l == waitApplied || l == waitReady {
		if err := botWaitTimeout(f.timeout); err != nil {
			return waitNone, err
		}
	}
	return l, nil
}

// botWaitTimeout refuses a wait timeout a bot cannot honor (contract 1.7, section 8): a bot's wait
// carries its seconds to the device check, which caps them at 10m, so a longer --timeout would be
// cut there while the wait on this side ran longer.
func botWaitTimeout(timeout time.Duration) error {
	if on, _, _, _ := botEnabled(); !on {
		return nil
	}
	if timeout < time.Second || timeout > 10*time.Minute {
		return usageErr("--timeout is at most 10m in bot mode")
	}
	return nil
}

// misplaced catches "--wait applied": a level written after a bare --wait is taken as a
// positional argument (a key, a resource), which would be written or looked up as such.
func (f *waitFlags) misplaced(args []string) error {
	if f.wait != string(waitReady) {
		return nil
	}
	for _, a := range args {
		if h := lookupHint(a); h != "" {
			return usageErr("%q looks like a --wait level, not an argument%s", a, h)
		}
	}
	return nil
}

// writeInfo describes a write for the waiter.
type writeInfo struct {
	revision string
	storage  string
	// statusTargets are override targets whose state must become final: resource ids, app: keys.
	statusTargets []string
	// removed: the write removed overrides, so their status entries disappear.
	removed bool
	// resources are the resource ids to verify on the device (applied, ready).
	resources []string
	// resourcesAfter, when set, recomputes resources from the view the platform published: a
	// change of an application's revision can add, rename or remove its resources.
	resourcesAfter func(v *api.ConfigTargetView) []string
	// versionCleared: the write removed the chart version override.
	versionCleared bool
	// image: resource id -> the container or image path whose new image the pods must run
	// ("" for the primary one). Absent: no image is expected.
	image map[string]string
	// gone: the write removed this local item; published and applied then mean "no longer there".
	gone *goneItem
	// added: the write added or replaced these local items; published and applied then mean "there, as written".
	added []*addedItem
	// hashBefore is the config hash device-controller had published before the first write of added.
	hashBefore string
	// off: the write turned resources off or on; published means the controller reports the state.
	off *offWait
	// stamps: resource id -> the teknoir.org/config-changed-at value the robot's copy must carry
	// (a resource turned on again is checked like an added local item).
	stamps map[string]string
}

// offWait follows an off (or on) write: the override keys it wrote, and, for off + applied, the
// items that must disappear from the robot.
type offWait struct {
	ids []string
	on  bool
	// revision is the overrides revision the write left behind: published means the controller
	// evaluated that revision (or a later one), not the state of an older one.
	revision string
	gone     []*goneItem
}

// waiter follows a change: published through the fleet API, applied and ready on the device.
type waiter struct {
	e      *cliEnv
	fl     *api.Fleet
	target string
	domain string
	ns     string
	device string
	level  waitLevel
	limit  time.Duration
	errw   io.Writer

	ex        deviceExec
	sigCtx    context.Context
	sigStop   context.CancelFunc
	lastView  *api.ConfigTargetView
	baselines map[string]helmBaseline
	lastMsg   map[string]string
	lastLine  string
	stage     string
	deadline  time.Time

	// botApproval is the device approval whose command this wait ran (bot mode only); botErr is
	// how the wait ended, for its result. The result is posted when the waiter closes.
	botApproval string
	botErr      error
	// botWaited records that the wait itself ran: an approval used without it (a failed write, an
	// unreachable device) never got an outcome of its own (contract 7.4).
	botWaited bool
	// botReport is the last check answer, which close writes once more after the children are gone
	// (contract 8): only the wait itself knows the answer it ran on.
	botReport *actReport
}

func (e *cliEnv) newWaiter(fl *api.Fleet, domain, ns, target string, level waitLevel, limit time.Duration, errw io.Writer) *waiter {
	if limit <= 0 {
		limit = defaultWaitTimeout
	}
	return &waiter{e: e, fl: fl, target: target, domain: domain, ns: ns, level: level, limit: limit, errw: errw,
		baselines: map[string]helmBaseline{}, lastMsg: map[string]string{}}
}

// close tears the waiter down. err is the wait's outcome when close ends it: an approval the wait
// used but never reached its own wait() is a failed wait, and posts its failure (exit 1), never 0.
func (w *waiter) close(err error) {
	if w.ex != nil {
		w.ex.Close()
		w.ex = nil
	}
	if w.sigStop != nil {
		w.sigStop()
		w.sigStop, w.sigCtx = nil, nil
	}
	if w.botReport != nil {
		// The act report, once more, after every child is gone: the last write is tnctl's own
		// (contract 8). A child could only have seen the path by a bug, and this wins over it.
		r := w.botReport
		class, approval := "", ""
		if r.Class != nil {
			class = *r.Class
		}
		if r.Approval != nil {
			approval = *r.Approval
		}
		writeActReport(r.Verb, r.Decision, class, approval)
	}
	if w.botApproval != "" {
		// The approval covered the whole wait: its result is how the wait ended, posted once, after
		// the device shell is gone.
		res := w.botErr
		if res == nil {
			res = err
		}
		if res == nil && !w.botWaited {
			// The approval was used but the wait never ran: that is a failure, never exit 0.
			res = newErr(codeError, "the wait ended before it could follow the change")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = w.fl.ApprovalResult(ctx, w.botApproval, resultExit(res), "")
		cancel()
		w.botApproval = ""
	}
}

// interruptible returns a context that ends on SIGINT, SIGTERM or SIGHUP, so that a killed
// tnctl returns through its deferred cleanup: the device login key is written to a temporary
// directory while a robot is checked, and the ssh master must not outlive the command. It is
// used from the first moment a shell to the device exists until close.
func (w *waiter) interruptible(ctx context.Context) context.Context {
	if w.sigCtx == nil {
		w.sigCtx, w.sigStop = signalContext(ctx)
	}
	return w.sigCtx
}

// progress prints a line to stderr when it differs from the last one for the same key.
func (w *waiter) progress(key, msg string) {
	if w.lastMsg[key] == msg {
		return
	}
	w.lastMsg[key] = msg
	w.lastLine = msg
	if key == "" {
		fmt.Fprintf(w.errw, "  %s\n", msg)
		return
	}
	fmt.Fprintf(w.errw, "  %s: %s\n", shownID(key), msg)
}

func (w *waiter) shell(ctx context.Context) (deviceExec, error) {
	if w.ex != nil {
		return w.ex, nil
	}
	if w.device == "" {
		v, _, err := w.fl.ConfigTarget(ctx, w.target)
		if err != nil {
			return nil, err
		}
		w.device = v.Target.Device
	}
	if on, _, _, _ := botEnabled(); on {
		ex, err := w.botShell(ctx)
		if err != nil {
			return nil, err
		}
		w.ex = ex
		return ex, nil
	}
	if w.e.newExec == nil {
		return nil, errors.New("running commands on devices is not available")
	}
	ex, err := w.e.newExec(ctx, w.domain, w.ns, w.device)
	if err != nil {
		return nil, err
	}
	w.ex = ex
	return ex, nil
}

// botShell is shell in bot mode: the wait asks the platform for a device grant first (verb
// config-wait, as root, with the canonical descriptor of the wait), and every probe of the wait
// then runs through the bot's device shell. At a refusal the check's own message is the answer.
func (w *waiter) botShell(ctx context.Context) (deviceExec, error) {
	if err := deviceOutsideTurn(); err != nil {
		return nil, err
	}
	if w.e.newExec == nil {
		return nil, errors.New("running commands on devices is not available")
	}
	sweepBotTmpDirs()
	req := newDeviceCheckRequest("config-wait", []string{w.device}, true, configWaitDescriptor(w.target, w.level), deviceSeconds(w.limit))
	var ex deviceExec
	err := deviceCheckRun{
		Fleet: w.fl, Req: req, Approved: &w.botApproval,
		LastAnswer: func(verb, decision, class, approval string) {
			r := actReport{V: 1, Verb: verb, Decision: decision}
			if class != "" {
				r.Class = &class
			}
			if approval != "" {
				r.Approval = &approval
			}
			w.botReport = &r
		},
		Run: func(grant string) error {
			var err error
			ex, err = w.e.newExec(withDeviceGrant(ctx, grant), w.domain, w.ns, w.device)
			return err
		},
	}.do(ctx)
	if err != nil {
		return nil, err
	}
	return ex, nil
}

// configWaitDescriptor is the canonical command a config wait's check carries (contract 1.3).
// Backstage never runs it; it feeds the approval card and the audit line.
func configWaitDescriptor(target string, level waitLevel) string {
	return "tnctl config " + shq(target) + " --wait=" + string(level)
}

// prepare runs before the write: for applied and ready it records what the device has now, so
// that "a new helm Job" can be told from the old one. It fails before anything is written when the
// device cannot be reached.
//
// A bot's prepare does nothing: its device check mints a grant whose TTL (the check's seconds plus a
// minute) does not cover a write the platform may hold for an approval for minutes. The check runs
// when the wait actually starts, after the write has returned, as the pure `config wait` does, and
// with the same limit; like that wait it runs without a baseline (a succeeded helm Job counts as
// applied).
func (w *waiter) prepare(ctx context.Context, ids []string) error {
	if w.level != waitApplied && w.level != waitReady {
		return nil
	}
	if on, _, _, _ := botEnabled(); on {
		return nil
	}
	ctx = w.interruptible(ctx)
	for _, id := range ids {
		kind, ns, name, err := checkID(id)
		if err != nil {
			return err
		}
		if kind != "HelmChart" {
			continue
		}
		ex, err := w.shell(ctx)
		if err == nil {
			var res execResult
			res, err = rootProbe(ctx, ex, helmProbeScript(ns, name, ns, false))
			if err == nil {
				w.baselines[id] = baselineFromSnapshot(parseHelmSnapshot(res.Stdout))
			}
		}
		if err != nil {
			if botShellErr(err) || errors.Is(err, context.Canceled) {
				// A bot's check answered (a refusal, a pending approval) with its own code and text;
				// a stopped wait ends as it is. A person keeps the hint: their ssh errors are not
				// the check's answer.
				return err
			}
			if isRootError(err) {
				return newErr(codeError, "cannot check the robot before the change: %v%s", err, rootWaitHint(err))
			}
			return newErr(codeError, "cannot check the robot before the change (%v); --wait=%s needs WireGuard SSH to %s. Use --wait=published, or see: tnctl wg status %s", err, w.level, orDash(w.device), orDash(w.device))
		}
	}
	return nil
}

// wait follows a written change up to the level. It returns nil when the level is reached.
func (w *waiter) wait(ctx context.Context, info writeInfo) (werr error) {
	defer func() { w.botErr = werr }()
	if w.level == waitNone {
		return nil
	}
	w.botWaited = true
	if w.level == waitApplied || w.level == waitReady {
		ctx = w.interruptible(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, w.limit)
	defer cancel()
	start := w.e.clock()
	w.deadline = start.Add(w.limit)

	w.stage = "published"
	var err error
	if info.off != nil {
		err = w.waitOffPublished(ctx, info.off)
		if err == nil && w.level == waitApplied && len(info.off.gone) > 0 {
			w.stage = string(w.level)
			for _, g := range info.off.gone {
				if err = w.waitGoneDevice(ctx, g); err != nil {
					break
				}
			}
		}
		if err == nil && info.off.on && (w.level == waitApplied || w.level == waitReady) && w.lastView != nil {
			// An orphan off has no row in any layer: there is nothing to install on the robot.
			rows := map[string]bool{}
			for _, r := range w.lastView.Configuration.Effective {
				rows[r.ID()] = true
			}
			var kept []string
			for _, id := range info.resources {
				if rows[id] {
					kept = append(kept, id)
					continue
				}
				w.progress(id, "no layer provides it any more: nothing to install")
			}
			info.resources = kept
		}
		if err == nil && info.off.on && (w.level == waitApplied || w.level == waitReady) && len(info.resources) > 0 {
			// An item turned on again is checked like an added one: the published stamp, a new helm
			// Job, a release. The stamp is the one the configuration published just now carries.
			w.stampExpectations(ctx, info)
		}
	} else if info.gone != nil {
		err = w.waitGonePublished(ctx, info.gone)
		if err == nil && (w.level == waitApplied || w.level == waitReady) && info.gone.revertsTo == "" {
			w.stage = string(w.level)
			err = w.waitGoneDevice(ctx, info.gone)
		}
	} else if len(info.added) > 0 {
		err = w.waitAddedPublished(ctx, info)
	} else {
		err = w.waitPublished(ctx, info)
	}
	if err == nil && info.resourcesAfter != nil && w.lastView != nil {
		info.resources = info.resourcesAfter(w.lastView)
	}
	if err == nil && (w.level == waitApplied || w.level == waitReady) && len(info.resources) > 0 {
		w.stage = string(w.level)
		err = w.waitDevice(ctx, info)
	}
	if err != nil {
		var st *stillThereError
		if errors.As(err, &st) {
			return newErr(codeTimeout, "%s", st.msg)
		}
		if errors.Is(err, context.Canceled) || (ctx.Err() == context.Canceled && !errors.Is(err, context.DeadlineExceeded)) {
			return newErr(codeError, "interrupted while waiting for the change to be %s (the change itself is written)", w.stage)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return newErr(codeTimeout, "timed out after %s waiting for the change to be %s (last state: %s)", w.limit, w.stage, orDash(w.lastLine))
		}
		return classify(err)
	}
	fmt.Fprintf(w.errw, "%s after %s\n", w.level, w.e.clock().Sub(start).Round(time.Second))
	return nil
}

// pause waits one poll interval, or reports the timeout when the deadline has passed.
func (w *waiter) pause(ctx context.Context) error {
	if !w.e.clock().Before(w.deadline) {
		return context.DeadlineExceeded
	}
	return w.e.sleepFor(ctx, w.e.interval())
}

// rootWaitHint is what to do when --wait cannot become root on the robot: the change itself
// does not need it.
func rootWaitHint(err error) string {
	if isRootError(err) {
		return "; use --wait=published, which does not look at the robot itself"
	}
	return ""
}

// transient tolerates a few failed polls (network, 5xx) before giving up.
type transient struct{ n int }

func (t *transient) fail(err error) error {
	// A dead login never recovers while waiting: end the wait at once. A failed refresh that
	// is only a network or server error does not match and is retried like any other poll.
	if errors.Is(err, auth.ErrSessionExpired) {
		return err
	}
	var ae *api.Error
	if errors.As(err, &ae) && (ae.IsAuth() || (ae.Status >= 400 && ae.Status < 500)) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	// The login user does not get root on the device: waiting does not change that, and a
	// rejected password must not be sent again.
	if isRootError(err) {
		return err
	}
	// A refusal that is not the network's: a bad request, a denied grant, too many requests or a
	// person's no are answers of this moment, not of a poll that will do better (contract 5.4).
	var ce *cliError
	if errors.As(err, &ce) {
		switch ce.code {
		case codeUsage, codeAuth, codeRateLimit, codeDeclined:
			return err
		}
	}
	if t.n++; t.n > 5 {
		return err
	}
	return nil
}

func (t *transient) ok() { t.n = 0 }

// revisionStamp matches the time part of a revision token: 20261019T081500Z-3f9a.
var revisionStamp = regexp.MustCompile(`^(\d{8}T\d{6}Z)-[0-9a-z]+$`)

// revisionSuperseded reports whether the controller's revision was written later than ours.
// Revisions are time-ordered tokens; within the same second the order is unknown, and revisions
// in another format are only ever equal or not.
func revisionSuperseded(have, written string) bool {
	h, w := revisionStamp.FindStringSubmatch(have), revisionStamp.FindStringSubmatch(written)
	return h != nil && w != nil && h[1] > w[1]
}

// waitPublished waits until the platform reports the change as evaluated and published:
// the controller's revision equals the written one and the states of the targets are final.
func (w *waiter) waitPublished(ctx context.Context, info writeInfo) error {
	var tr transient
	for {
		v, _, err := w.fl.ConfigTarget(ctx, w.target)
		if err != nil {
			if ferr := tr.fail(err); ferr != nil {
				return ferr
			}
			w.progress("", "published: retrying after "+err.Error())
		} else {
			tr.ok()
			ok, perr := w.publishedState(v, info)
			if perr != nil {
				return perr
			}
			if ok {
				return nil
			}
		}
		if err := w.pause(ctx); err != nil {
			return err
		}
	}
}

// publishedState evaluates one view: (reached, error). An error means the platform rejected the
// override (exit code 5).
func (w *waiter) publishedState(v *api.ConfigTargetView, info writeInfo) (bool, error) {
	if info.revision != "" && v.OverridesRevision != info.revision {
		if !revisionSuperseded(v.OverridesRevision, info.revision) {
			w.progress("", fmt.Sprintf("published: waiting for the controller to evaluate revision %s (it has %s)", info.revision, orDash(v.OverridesRevision)))
			return false, nil
		}
		// Somebody else wrote after us: the controller works on their revision, which has ours in it.
		w.progress("", fmt.Sprintf("published: revision %s was superseded by %s, following that one", info.revision, v.OverridesRevision))
	}
	w.lastView = v
	if info.storage == api.StorageLocalItem {
		return true, nil // an in-place change to a local item has no override state
	}
	states := map[string]api.OverrideStatus{}
	for _, s := range v.OverrideStatus {
		states[s.Target] = s
	}
	allFinal := true
	for _, t := range info.statusTargets {
		s, ok := states[t]
		if !ok {
			if info.removed {
				continue
			}
			continue // evaluated, nothing reported: treat as in effect
		}
		switch s.State {
		case api.StateActive, api.StateRedundant, api.StateOff:
			// off is the controller's final verdict too: it published the configuration without the
			// item, so there is nothing left to wait for.
		case api.StatePending, "":
			allFinal = false
			w.progress(t, "pending")
		default: // invalid, no-target, not-applicable
			msg := s.State
			if s.Message != "" {
				msg += ": " + s.Message
			}
			return false, newErr(codeRejected, "%s was not applied: the platform reports the override as %s", t, msg)
		}
	}
	return allFinal, nil
}

// devCheck is one resource followed on the device.
type devCheck struct {
	id, kind, ns, name string
	helm               *expectedHelm
	wl                 *expectedWorkload
	stab               stability
	finished           bool
	// added marks an item written by config add or edit: it is checked from the item itself, and
	// stamp is the config-changed-at value its copy on the robot must carry ("" when unknown).
	added bool
	stamp string
}

// waitDevice waits until every resource is applied (and ready) on the robot.
func (w *waiter) waitDevice(ctx context.Context, info writeInfo) error {
	ex, err := w.shell(ctx)
	if err != nil {
		// A bot's check answer keeps its own exit code and text; the generic hint would hide it.
		if botShellErr(err) {
			return err
		}
		return newErr(codeError, "cannot check the robot: %v (see: tnctl wg status %s)", err, orDash(w.device))
	}
	var checks []*devCheck
	for _, id := range info.resources {
		c, err := w.expectation(ctx, id, info)
		if err != nil {
			if exitCodeOf(err) == codeNotFound {
				// The resource is no longer in the configuration (the change removed or renamed it):
				// there is nothing of it to find on the device.
				w.progress(id, "no longer part of the configuration, not checked")
				continue
			}
			return err
		}
		if c != nil {
			checks = append(checks, c)
		}
	}
	var tr transient
	for {
		remaining := 0
		for _, c := range checks {
			if c.finished {
				continue
			}
			res, err := w.checkOnce(ctx, ex, c)
			if err != nil {
				if ferr := tr.fail(err); ferr != nil {
					if botShellErr(ferr) {
						// A refusal (the ssh side channel's answer) is the wait's answer as it is.
						return ferr
					}
					return newErr(codeError, "cannot check the robot: %v%s", ferr, rootWaitHint(ferr))
				}
				w.progress(c.id, "retrying after "+err.Error())
				remaining++
				continue
			}
			tr.ok()
			switch res.state {
			case checkDone:
				c.finished = true
				w.progress(c.id, res.msg)
			case checkUnhealthy:
				return newErr(codeUnhealthy, "%s: %s", shownID(c.id), res.msg)
			case checkFatal:
				return newErr(codeError, "%s: %s", shownID(c.id), res.msg)
			default:
				w.progress(c.id, res.msg)
				remaining++
			}
		}
		if remaining == 0 {
			return nil
		}
		if err := w.pause(ctx); err != nil {
			return err
		}
	}
}

// expectation reads what the device must have for one resource, from the platform's rendered item.
func (w *waiter) expectation(ctx context.Context, id string, info writeInfo) (*devCheck, error) {
	kind, ns, name, err := checkID(id)
	if err != nil {
		return nil, err
	}
	for _, a := range info.added {
		if a.id == id {
			return w.addedCheck(a), nil
		}
	}
	d, _, err := w.fl.ConfigResource(ctx, w.target, id, false)
	if err != nil {
		return nil, classify(err)
	}
	if d.Resource.Status == api.StatusOff {
		// Off on this robot: nothing is installed to check; the values apply when it is turned on.
		w.progress(id, "off on this robot: the values apply when it is turned on")
		return nil, nil
	}
	c := &devCheck{id: id, kind: kind, ns: ns, name: name}
	if st := info.stamps[id]; st != "" {
		// A resource turned on again is checked like an added local item: the robot's copy must
		// carry the stamp the platform published, a new helm Job must succeed, a release must exist.
		c.added, c.stamp = true, st
	}
	want := ""
	if sel, ok := info.image[id]; ok {
		want = pickImage(d.Images, sel)
	}
	if kind == "HelmChart" {
		h := &expectedHelm{targetNS: ns, wantImage: want, stamp: c.stamp}
		if vc := digStr(d.Rendered, "spec", "valuesContent"); vc != "" {
			h.values = parseValuesYAML(vc)
			if h.values == nil {
				h.values = obj{}
			}
		} else if d.Resource.Values != nil {
			h.values = d.Resource.Values.Merged
		}
		h.version = digStr(d.Rendered, "spec", "version")
		if h.version == "" && d.Resource.Chart != nil {
			h.version = d.Resource.Chart.Version
		}
		h.noVersion = info.versionCleared && h.version == ""
		if t := digStr(d.Rendered, "spec", "targetNamespace"); t != "" {
			h.targetNS = t
		} else if d.Resource.Chart != nil && d.Resource.Chart.TargetNamespace != "" {
			h.targetNS = d.Resource.Chart.TargetNamespace
		}
		c.helm = h
		return c, nil
	}
	wl := &expectedWorkload{kind: kind, images: containerImages(podSpecOf(kind, d.Rendered))}
	if len(wl.images) == 0 {
		for _, im := range d.Resource.Images {
			wl.images[im.Container] = im.Image
		}
	}
	if _, ok := info.image[id]; ok {
		// Follow the image change: the new pods run every image of the published template.
		for _, im := range wl.images {
			wl.wantImages = append(wl.wantImages, im)
		}
		sort.Strings(wl.wantImages)
	}
	c.wl = wl
	return c, nil
}

// pickImage returns the current image of the image key with path sel, else the primary one.
func pickImage(keys []api.ImageKey, sel string) string {
	for _, k := range keys {
		if sel != "" && k.Path == sel {
			return k.Current
		}
	}
	for _, k := range keys {
		if k.Primary {
			return k.Current
		}
	}
	if len(keys) > 0 {
		return keys[0].Current
	}
	return ""
}

// checkOnce probes the device once for one resource and judges the output.
func (w *waiter) checkOnce(ctx context.Context, ex deviceExec, c *devCheck) (checkResult, error) {
	needReady := w.level == waitReady
	now := w.e.clock()
	if c.helm != nil {
		res, err := rootProbe(ctx, ex, helmProbeScript(c.ns, c.name, c.helm.targetNS, needReady))
		if err != nil {
			return checkResult{}, err
		}
		snap := parseHelmSnapshot(res.Stdout)
		job := "helm-install-" + c.name
		r := evalHelmApplied(*c.helm, w.baselines[c.id], snap, job)
		if r.state == checkUnhealthy {
			if lr, err := ex.RunRoot(ctx, helmJobLogScript(c.ns, c.name)); err == nil && strings.TrimSpace(lr.Stdout) != "" {
				r.msg += "; last log lines:\n" + indent(strings.TrimSpace(lr.Stdout), "    ")
			}
		}
		if r.state == checkDone && c.added {
			rr, err := rootProbe(ctx, ex, releaseProbeScript(c.helm.targetNS, c.name))
			if err != nil {
				return checkResult{}, err
			}
			r = evalReleaseInstalled(c.name, c.helm.targetNS, rr.Stdout)
		}
		if r.state != checkDone || !needReady {
			return r, nil
		}
		wls := releaseWorkloads(snap.workloads, c.name)
		if len(wls) == 0 {
			if snap.workloadsErr != "" {
				return pending("applied; cannot list the release's workloads: %s", snap.workloadsErr), nil
			}
			return done("applied; the release has no Deployment, StatefulSet or DaemonSet"), nil
		}
		return w.readiness(&c.stab, now, evalPodsReady(wls, snap.pods, c.helm.wantImage)), nil
	}

	res, err := rootProbe(ctx, ex, workloadProbeScript(c.kind, c.ns, c.name))
	if err != nil {
		return checkResult{}, err
	}
	secs := parseSections(res.Stdout)
	o, errText := parseObj(secs["obj"])
	if o == nil && errText != "" {
		return pending("cannot read %s on the device: %s", c.kind, errText), nil
	}
	r := evalWorkloadApplied(*c.wl, o)
	if r.state == checkDone && c.added {
		r = evalAddedApplied(c, o)
	}
	if r.state != checkDone || !needReady {
		return r, nil
	}
	var pods []obj
	if p, _ := parseObj(secs["pods"]); p != nil {
		for _, it := range digList(p, "items") {
			if po, ok := it.(obj); ok {
				pods = append(pods, po)
			}
		}
	}
	switch c.kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		o["kind"] = c.kind
		return w.readiness(&c.stab, now, evalPodsReady([]obj{o}, pods, c.wl.wantImages...)), nil
	case "Pod":
		if ok, why := podReady(o); !ok {
			c.stab.reset()
			return pending("pod %s: %s", c.name, why), nil
		}
		return w.readiness(&c.stab, now, readyResult{checkResult: done("pod ready"), sig: fmt.Sprint(podRestarts(o))}), nil
	}
	if c.added {
		if c.kind == "Job" {
			return evalJobComplete(o), nil
		}
		return done("%s applied", c.kind), nil
	}
	return done("%s applied (jobs have no readiness to wait for)", c.kind), nil
}

// readiness turns a ready verdict into done only after the signature stayed unchanged for readyStableFor.
func (w *waiter) readiness(st *stability, now time.Time, r readyResult) checkResult {
	if r.state != checkDone {
		st.reset()
		return r.checkResult
	}
	if for_ := st.observe(r.sig, now); for_ < readyStableFor {
		return pending("%s; checking for restarts (%s of %s)", r.msg, for_.Round(time.Second), readyStableFor)
	}
	return done("%s, no restarts for %s", r.msg, readyStableFor)
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
