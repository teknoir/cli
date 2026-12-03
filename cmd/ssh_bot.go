package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/teknoir/cli/pkg/api"
	"github.com/teknoir/cli/pkg/sshsign"
	wgapi "github.com/teknoir/wg-tunnel/pkg/api"
)

// sshSocketWait bounds the wait for the in-process ssh-agent to listen before ssh starts.
const sshSocketWait = 5 * time.Second

// botSSH is the bot half of one device shell: the in-process agent that signs through the platform,
// the temporary directory with the public key and the known_hosts file, and the side channels the
// parent reads after ssh hangs up.
type botSSH struct {
	grant      string
	statusPath string
	socket     string

	cancel context.CancelFunc
	done   chan struct{}

	mu         sync.Mutex
	status     int
	code       string
	message    string
	hadRefusal bool
}

// record keeps the last refusal of the platform's signing route, for the parent (contract 5.4).
func (b *botSSH) record(err error) {
	var ae *api.Error
	if !errors.As(err, &ae) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status, b.code, b.message, b.hadRefusal = ae.Status, ae.Code, ae.Message, true
}

// refusal is the last refusal the agent's signing hit.
func (b *botSSH) refusal() (status int, code, message string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status, b.code, b.message, b.hadRefusal
}

// forgetSideChannels clears what an earlier ssh run's wg-proxy child and agent may have left, so
// that a poll after it never reads a stale refusal (contract 5.4): the status file goes, and the
// agent forgets its last refusal.
func (b *botSSH) forgetSideChannels() {
	if b.statusPath != "" {
		_ = os.Remove(b.statusPath)
	}
	b.mu.Lock()
	b.status, b.code, b.message, b.hadRefusal = 0, "", "", false
	b.mu.Unlock()
}

// Close stops the agent and waits for its socket to go away.
func (b *botSSH) Close() {
	b.cancel()
	select {
	case <-b.done:
	case <-time.After(2 * time.Second):
	}
}

// openBotWGSSH prepares an ssh to a device over WireGuard for a bot: the device's public key comes
// from the platform, every signature is made there, and the private key never reaches this
// computer. The caller must Close the returned session.
func openBotWGSSH(domain, ns, deviceName string, login *api.BotDeviceLogin, fl *api.Fleet, grant string) (*wgSSHSession, *botSSH, error) {
	if err := validateWGTarget(ns, deviceName, 22); err != nil {
		return nil, nil, err
	}
	username := strings.TrimSpace(login.Username)
	if err := validLoginName(username); err != nil {
		return nil, nil, err
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(login.PublicSSHKey) + "\n"))
	if err != nil {
		return nil, nil, fmt.Errorf("the platform's public key for device %s is not an SSH key: %w", deviceName, err)
	}

	hubURL := resolveWGOption(sshWGHubURL, envWGHub, defaultHubURL(domain))
	if err := validateHubURL(hubURL); err != nil {
		return nil, nil, err
	}
	if err := validateHubHost(hubURL, domain); err != nil {
		return nil, nil, err
	}
	turn := resolveWGOption(sshTURNServer, envWGTurnServer, "")

	exe, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot locate the tnctl executable: %w", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return nil, nil, fmt.Errorf("cannot locate the tnctl executable: %w", err)
	}

	// 0700 directory with the public key and the known_hosts file that wg-proxy fills in; removed
	// when ssh ends. No private key is ever written here.
	tmpDir, err := os.MkdirTemp("", "tnctl-wg-*")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create temporary directory: %w", err)
	}
	fail := func(err error) (*wgSSHSession, *botSSH, error) {
		_ = os.RemoveAll(tmpDir)
		return nil, nil, err
	}

	pubKeyFile := filepath.Join(tmpDir, deviceName+".pub")
	if err := os.WriteFile(pubKeyFile, []byte(strings.TrimSpace(login.PublicSSHKey)+"\n"), 0o600); err != nil {
		return fail(fmt.Errorf("failed to write the device's public key to a temporary file: %w", err))
	}
	knownHosts := filepath.Join(tmpDir, "known_hosts")
	statusPath := filepath.Join(tmpDir, "wg-status.json")

	agentDir := filepath.Join(tmpDir, "agent")
	if err := os.Mkdir(agentDir, 0o700); err != nil {
		return fail(fmt.Errorf("failed to create the ssh agent directory: %w", err))
	}
	socket := filepath.Join(agentDir, "agent.sock")

	agentCtx, cancel := context.WithCancel(context.Background())
	b := &botSSH{grant: grant, statusPath: statusPath, socket: socket, cancel: cancel, done: make(chan struct{})}
	agent := sshsign.New([]sshsign.Key{{Public: pub, Comment: deviceName}}, botSigner(fl, grant, deviceName, b))
	serveErr := make(chan error, 1)
	go func() {
		defer close(b.done)
		serveErr <- agent.Serve(agentCtx, socket)
	}()
	if err := waitForAgentSocket(socket, serveErr); err != nil {
		cancel()
		<-b.done
		return fail(err)
	}

	proxy := buildProxyCommand(proxyArgs{
		Exe: exe, Domain: "", Namespace: ns, Device: deviceName, Port: 22,
		KnownHostsFile: knownHosts, StatusFile: statusPath, TURNServer: turn, HubURL: hubURL,
	}, runtime.GOOS)

	sess := &wgSSHSession{
		baseArgs:  buildBotSSHArgs(proxy, knownHosts, wgapi.KnownHostsAlias(ns, deviceName), pubKeyFile, socket, username, deviceName),
		password:  login.Password,
		tmpDir:    tmpDir,
		device:    deviceName,
		namespace: ns,
	}
	return sess, b, nil
}

// botSigner is the agent's SignFunc: the platform signs the exact payload with the device's key,
// and the answer is parsed as (format, blob) before it goes back to ssh. Every refusal the sign
// route sends is kept on b, for the parent (contracts 3.3 and 5.4).
func botSigner(fl *api.Fleet, grant, device string, b *botSSH) sshsign.SignFunc {
	return func(ctx context.Context, _ ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
		blob, err := fl.SSHSign(ctx, grant, device, signDataB64(data), alg)
		if err != nil {
			b.record(err)
			return nil, err
		}
		return parseSSHSignature(blob, alg)
	}
}

// waitForAgentSocket waits until the agent listens, or the agent failed first.
func waitForAgentSocket(socket string, serveErr <-chan error) error {
	deadline := time.Now().Add(sshSocketWait)
	for {
		if _, err := os.Lstat(socket); err == nil {
			return nil
		}
		select {
		case err := <-serveErr:
			if err == nil {
				err = errors.New("the ssh agent stopped")
			}
			return fmt.Errorf("the ssh agent could not start: %w", err)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return errors.New("the ssh agent did not start")
		}
	}
}

// buildBotSSHArgs is the ssh argument list of a bot's device shell: the device's public key is
// listed (-i) and nothing else is offered (IdentitiesOnly), and every signature comes from the
// in-process agent (IdentityAgent). There is no ControlMaster: a --wait poll reconnects. Nothing of
// the user's own ssh config may reach the device: no master or socket, no forwards, no local
// command, and never the user's agent.
func buildBotSSHArgs(proxyCommand, knownHosts, hostKeyAlias, pubKeyFile, agentSocket, username, deviceName string) []string {
	// -F none comes first: no ssh configuration file is read, so nothing listed in the user's own
	// config (SendEnv, IdentityFile, CertificateFile, Match exec) can reach the device. Every
	// option tnctl needs is on this line.
	return []string{
		"-F", "none",
		"-o", "ProxyCommand=" + proxyCommand,
		"-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "StrictHostKeyChecking=yes",
		"-o", "HostKeyAlias=" + hostKeyAlias,
		"-o", "ServerAliveInterval=30",
		"-o", "IdentityAgent=" + agentSocket,
		"-o", "IdentitiesOnly=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ClearAllForwardings=yes",
		"-o", "PermitLocalCommand=no",
		"-o", "ForwardAgent=no",
		"-i", pubKeyFile,
		username + "@" + deviceName,
	}
}

// botLoginFor reads one device's login with a device grant and returns it.
func botLoginFor(ctx context.Context, fl *api.Fleet, grant, deviceName string) (*api.BotDeviceLogin, error) {
	res, _, err := fl.BotLogin(ctx, grant, []string{deviceName})
	if err != nil {
		return nil, err
	}
	for _, d := range res.Devices {
		if d.Name == deviceName {
			return &d, nil
		}
	}
	for _, n := range res.NotReady {
		if n == deviceName {
			return nil, newErr(codeError, "device %s has no usable login key or username yet: the platform is still creating its key pair", deviceName)
		}
	}
	return nil, newErr(codeNotFound, "device %s is not known to the bot's device access", deviceName)
}

// botRefusal is the parent's view of a failed bot device shell: the wg-proxy child's status file
// first, then the agent's last refusal (contract 5.4).
func (w *wgExec) botRefusal() (status int, code, message string, ok bool) {
	if w.bot == nil {
		return 0, "", "", false
	}
	if st, c, found := readStatusFile(w.bot.statusPath); found {
		return st, c, "", true
	}
	return w.bot.refusal()
}

// sshFailedBot returns the refusal behind an ssh exit of 255, if there is one.
func sshFailedBot(ex deviceExec) error {
	type refusalSource interface {
		botRefusal() (status int, code, message string, ok bool)
	}
	src, ok := ex.(refusalSource)
	if !ok {
		return nil
	}
	status, code, message, ok := src.botRefusal()
	if !ok {
		return nil
	}
	ns, dev := "", ""
	if w, ok := ex.(*wgExec); ok && w.sess != nil {
		ns, dev = w.sess.namespace, w.sess.device
	}
	return deviceRefusal(status, code, message, ns, dev)
}

// botSSHCommand is the ssh command of a bot's device shell, with the grant only in its
// environment (and never forwarded to the device).
func botSSHCommand(ctx context.Context, args []string, grant string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Env = botChildEnv(grant)
	// The ProxyCommand (tnctl wg-proxy) holds ssh's stderr pipe: without this, a killed ssh would
	// leave Wait blocked on the pipe until the proxy gives up, tens of seconds after --timeout.
	cmd.WaitDelay = sshWaitDelay
	return cmd
}

// sshWaitDelay bounds how long Wait holds on after ssh is gone: the pipes are closed then, and a
// ProxyCommand child cannot keep the command waiting.
const sshWaitDelay = 2 * time.Second
