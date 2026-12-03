package sshsign

// The end-to-end test: a real OpenSSH server (sshd) and a real OpenSSH client (ssh) on this host,
// with the client's only key held by an Agent whose SignFunc is an in-test "platform" that keeps
// the device's private key in memory. No private key file exists for the device: the client sees
// the public key on the agent socket and nothing else.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// writeVectors makes TestOpenSSH write testdata/userauth_vectors.json.
var writeVectors = flag.Bool("write-vectors", false,
	"write testdata/userauth_vectors.json from the payloads the real OpenSSH client signed")

// signedPayload is one user authentication request the real client asked the agent to sign.
type signedPayload struct {
	name         string
	alg          string
	method       string
	user         string
	sessionIDLen int
	data         []byte
	keyBlob      []byte
	hostKeyBlob  []byte
}

// recorder collects the payloads one case's SignFunc saw.
type recorder struct {
	mu       sync.Mutex
	attempts int
	payloads []signedPayload
}

func (r *recorder) signed(p signedPayload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts++
	r.payloads = append(r.payloads, p)
}

func (r *recorder) attempted() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts
}

func (r *recorder) all() []signedPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]signedPayload(nil), r.payloads...)
}

// newPlatformSigner is the in-test platform: it checks the request is a user authentication for
// pub with alg, the current user and the server's host key, records it, and signs it with the
// in-memory private key.
func newPlatformSigner(t *testing.T, rec *recorder, signer ssh.Signer, machineUser string, hostKey ssh.PublicKey) SignFunc {
	t.Helper()
	algorithmSigner, ok := signer.(ssh.AlgorithmSigner)
	if !ok {
		t.Fatalf("test signer does not support choosing a signature algorithm")
	}
	return func(_ context.Context, pub ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
		req, err := ParseUserauthRequest(data)
		if err != nil {
			return nil, fmt.Errorf("platform: %w", err)
		}
		if err := req.Check(machineUser, pub, alg, hostKey); err != nil {
			return nil, fmt.Errorf("platform: %w", err)
		}
		rec.signed(signedPayload{
			alg:          req.Alg,
			method:       req.Method,
			user:         req.User,
			sessionIDLen: len(req.SessionID),
			data:         append([]byte(nil), data...),
			keyBlob:      append([]byte(nil), req.KeyBlob...),
			hostKeyBlob:  append([]byte(nil), req.HostKeyBlob...),
		})
		return algorithmSigner.SignWithAlgorithm(rand.Reader, data, alg)
	}
}

// TestOpenSSH authenticates with the system ssh through the Agent to the system sshd, for
// rsa-sha2-256 and rsa-sha2-512, and checks the refusals: the legacy SHA-1 algorithm, an
// unauthorized key, and a platform that refuses to sign.
func TestOpenSSH(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end test: skipped in short mode")
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skipf("ssh client not found: %v", err)
	}
	const sshdPath = "/usr/sbin/sshd"
	if _, err := os.Stat(sshdPath); err != nil {
		t.Skipf("%s not found: %v", sshdPath, err)
	}
	me, err := user.Current()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod temp dir: %v", err)
	}

	// The device's key: only ever in this process's memory.
	deviceKey, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatalf("generate device key: %v", err)
	}
	deviceSigner, err := ssh.NewSignerFromKey(deviceKey)
	if err != nil {
		t.Fatalf("device signer: %v", err)
	}
	devicePub := deviceSigner.PublicKey()

	// A second RSA key, for the case where the agent holds a key the server does not authorize.
	decoyKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate decoy key: %v", err)
	}
	decoySigner, err := ssh.NewSignerFromKey(decoyKey)
	if err != nil {
		t.Fatalf("decoy signer: %v", err)
	}
	decoyPub := decoySigner.PublicKey()

	// sshd's own host key is the only private key that may exist on disk.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostBlock, err := ssh.MarshalPrivateKey(hostPriv, "")
	if err != nil {
		t.Fatalf("marshal host key: %v", err)
	}
	hostPub, err := ssh.NewPublicKey(hostPriv.Public())
	if err != nil {
		t.Fatalf("host public key: %v", err)
	}
	hostKeyPath := filepath.Join(dir, "host_ed25519")
	writeFile(t, hostKeyPath, pem.EncodeToMemory(hostBlock), 0o600)

	authorizedKeysPath := filepath.Join(dir, "authorized_keys")
	writeFile(t, authorizedKeysPath, ssh.MarshalAuthorizedKey(devicePub), 0o600)

	// Only public keys on disk, and none of them named like a private key.
	devicePubPath := filepath.Join(dir, "device.pub")
	writeFile(t, devicePubPath, ssh.MarshalAuthorizedKey(devicePub), 0o644)
	decoyPubPath := filepath.Join(dir, "decoy.pub")
	writeFile(t, decoyPubPath, ssh.MarshalAuthorizedKey(decoyPub), 0o644)

	knownHostsPath := filepath.Join(dir, "known_hosts")
	port := startSSHD(t, sshdPath, dir, hostKeyPath, authorizedKeysPath)

	env := &openSSHEnv{
		ssh:        sshPath,
		dir:        dir,
		port:       port,
		user:       me.Username,
		knownHosts: knownHostsPath,
	}

	var successful []signedPayload

	t.Run("sha256", func(t *testing.T) {
		rec := &recorder{}
		a := New([]Key{{Public: devicePub, HostKey: hostPub, Comment: "device"}},
			newPlatformSigner(t, rec, deviceSigner, me.Username, hostPub))
		sock := serveAgent(t, dir, "sha256", a)
		out, diag, err := env.run(t, "sha256", sock, devicePubPath, ssh.KeyAlgoRSASHA256)
		if err != nil {
			t.Fatalf("ssh did not log in with rsa-sha2-256: %v\n%s", err, diag)
		}
		if got := strings.TrimSpace(out); got != "ok-sha256" {
			t.Fatalf("remote command printed %q, want %q\n%s", got, "ok-sha256", diag)
		}
		payloads := rec.all()
		if len(payloads) == 0 {
			t.Fatal("the client logged in without asking the agent to sign")
		}
		assertHostBound(t, payloads, hostPub)
		for i := range payloads {
			payloads[i].name = fmt.Sprintf("sha256-%d", i+1)
		}
		successful = append(successful, payloads...)
	})

	t.Run("sha512", func(t *testing.T) {
		rec := &recorder{}
		a := New([]Key{{Public: devicePub, HostKey: hostPub, Comment: "device"}},
			newPlatformSigner(t, rec, deviceSigner, me.Username, hostPub))
		sock := serveAgent(t, dir, "sha512", a)
		out, diag, err := env.run(t, "sha512", sock, devicePubPath, ssh.KeyAlgoRSASHA512)
		if err != nil {
			t.Fatalf("ssh did not log in with rsa-sha2-512: %v\n%s", err, diag)
		}
		if got := strings.TrimSpace(out); got != "ok-sha512" {
			t.Fatalf("remote command printed %q, want %q\n%s", got, "ok-sha512", diag)
		}
		payloads := rec.all()
		if len(payloads) == 0 {
			t.Fatal("the client logged in without asking the agent to sign")
		}
		assertHostBound(t, payloads, hostPub)
		for i := range payloads {
			payloads[i].name = fmt.Sprintf("sha512-%d", i+1)
		}
		successful = append(successful, payloads...)
	})

	t.Run("ssh-rsa refused", func(t *testing.T) {
		// sshd 10 refuses ssh-rsa before the agent sees a request, so this case runs its own
		// sshd that accepts the legacy algorithm.
		rsaPort := startSSHD(t, sshdPath, dir, hostKeyPath, authorizedKeysPath,
			"PubkeyAcceptedAlgorithms +ssh-rsa")
		rsaEnv := *env
		rsaEnv.port = rsaPort

		rec := &recorder{}
		counting := &countingAgent{
			Agent: New([]Key{{Public: devicePub, HostKey: hostPub, Comment: "device"}},
				newPlatformSigner(t, rec, deviceSigner, me.Username, hostPub)),
		}
		sock := serveAgent(t, dir, "sshrsa", counting)
		out, diag, err := rsaEnv.run(t, "ssh-rsa", sock, devicePubPath, ssh.KeyAlgoRSA)
		if err == nil {
			t.Fatalf("ssh logged in with the legacy ssh-rsa algorithm: %q\n%s", out, diag)
		}
		calls := counting.snapshot()
		if len(calls) == 0 {
			t.Fatalf("the client never asked the agent for a legacy signature: %v\n%s", err, diag)
		}
		asked := false
		for _, c := range calls {
			if c.flags != 0 {
				continue
			}
			asked = true
			if c.err == nil {
				t.Errorf("the agent signed a legacy ssh-rsa (flags 0) request")
			}
		}
		if !asked {
			t.Errorf("the agent was never asked with flags 0; calls: %+v", calls)
		}
		if rec.attempted() != 0 {
			t.Errorf("the platform signed %d legacy requests", rec.attempted())
		}
		t.Logf("legacy ssh-rsa refused as expected: %v", err)
	})

	t.Run("unauthorized key", func(t *testing.T) {
		// The agent lists a different RSA key than authorized_keys, and the server rejects it.
		rec := &recorder{}
		a := New([]Key{{Public: decoyPub, HostKey: hostPub, Comment: "decoy"}},
			newPlatformSigner(t, rec, decoySigner, me.Username, hostPub))
		sock := serveAgent(t, dir, "decoy", a)

		// The identity the other cases name is not in this agent, so the login fails locally.
		if out, diag, err := env.run(t, "decoy", sock, devicePubPath, ssh.KeyAlgoRSASHA256); err == nil {
			t.Fatalf("ssh logged in with an identity the agent does not hold: %q\n%s", out, diag)
		}
		// Offering the key the agent does hold fails on the server: authorized_keys lists only
		// the device key. The client asks the server before it signs, so the agent may never be
		// asked; the login must fail either way.
		out, diag, err := env.run(t, "decoy", sock, decoyPubPath, ssh.KeyAlgoRSASHA256)
		if err == nil {
			t.Fatalf("ssh logged in with a key the server does not authorize: %q\n%s", out, diag)
		}
		t.Logf("unauthorized key refused as expected (the agent was asked to sign %d times): %v",
			rec.attempted(), err)
	})

	t.Run("platform refuses", func(t *testing.T) {
		rec := &recorder{}
		refuse := func(context.Context, ssh.PublicKey, []byte, string) (*ssh.Signature, error) {
			rec.mu.Lock()
			rec.attempts++
			rec.mu.Unlock()
			return nil, errors.New("platform: refused by the test")
		}
		a := New([]Key{{Public: devicePub, HostKey: hostPub, Comment: "device"}}, refuse)
		sock := serveAgent(t, dir, "refused", a)
		out, diag, err := env.run(t, "refused", sock, devicePubPath, ssh.KeyAlgoRSASHA256)
		if err == nil {
			t.Fatalf("ssh logged in although the platform refused to sign: %q\n%s", out, diag)
		}
		if rec.attempted() == 0 {
			t.Fatalf("the client never asked the agent to sign: %v\n%s", err, diag)
		}
		t.Logf("refused signature failed the login as expected: %v", err)
	})

	// No device private key may exist anywhere in the test directory. Only sshd's host key is
	// allowed to be private.
	walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || path == hostKeyPath || !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte("PRIVATE KEY")) {
			t.Errorf("%s contains a private key", path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk test directory: %v", walkErr)
	}

	methods := make(map[string]bool)
	for _, p := range successful {
		methods[p.method] = true
	}
	for m := range methods {
		t.Logf("METHOD SEEN: %s", m)
	}
	if !methods[MethodPublicKeyHostBound] {
		t.Logf("note: the client used %q, not %q (both are accepted)",
			MethodPublicKey, MethodPublicKeyHostBound)
	}

	if *writeVectors {
		var vs []vector
		for _, p := range successful {
			vs = append(vs, vector{
				Name:              p.name,
				Alg:               p.alg,
				Method:            p.method,
				User:              p.user,
				SessionIDLen:      p.sessionIDLen,
				DataBase64:        base64.StdEncoding.EncodeToString(p.data),
				KeyBlobBase64:     base64.StdEncoding.EncodeToString(p.keyBlob),
				HostKeyBlobBase64: base64.StdEncoding.EncodeToString(p.hostKeyBlob),
			})
		}
		if len(vs) == 0 {
			t.Fatal("no successful payloads to write")
		}
		b, err := json.MarshalIndent(vs, "", "  ")
		if err != nil {
			t.Fatalf("marshal vectors: %v", err)
		}
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatalf("create testdata: %v", err)
		}
		if err := os.WriteFile(filepath.Join("testdata", "userauth_vectors.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write vectors: %v", err)
		}
		t.Logf("wrote %d test vectors", len(vs))
	}
}

// openSSHEnv runs the system ssh against the test sshd.
type openSSHEnv struct {
	ssh        string
	dir        string
	port       string
	user       string
	knownHosts string
}

// run runs one ssh login as the current user, through the agent at sock and the public key in
// identityFile, with algorithm alg. It returns the command's stdout and ssh's stderr.
func (e *openSSHEnv) run(t *testing.T, name, sock, identityFile, alg string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.ssh,
		"-F", "/dev/null",
		"-o", "BatchMode=yes",
		"-o", "IdentityAgent="+sock,
		"-o", "IdentitiesOnly=yes",
		"-i", identityFile,
		"-o", "UserKnownHostsFile="+e.knownHosts,
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "PubkeyAcceptedAlgorithms="+alg,
		"-p", e.port,
		e.user+"@127.0.0.1",
		"echo", "ok-"+name,
	)
	cmd.Env = withoutEnv(os.Environ(), "SSH_AUTH_SOCK")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("ssh timed out after 20s: %w", ctx.Err())
	}
	if err != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("ssh: %w\n%s", err, stderr.String())
	}
	return stdout.String(), stderr.String(), nil
}

// agentServer is what serveAgent serves: an *Agent, or a test wrapper around one.
type agentServer interface {
	Serve(ctx context.Context, socketPath string) error
}

// serveAgent serves a on a fresh socket inside dir and stops it when the test ends.
func serveAgent(t *testing.T, dir, name string, a agentServer) string {
	t.Helper()
	sockDir := filepath.Join(dir, name)
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatalf("create agent directory: %v", err)
	}
	socket := filepath.Join(sockDir, "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- a.Serve(ctx, socket) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("agent Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("agent Serve did not stop")
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			return socket
		}
		select {
		case err := <-errc:
			t.Fatalf("agent Serve: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("agent socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startSSHD writes an sshd_config into dir, starts sshd in the foreground, and waits until it
// accepts connections. It returns the port.
func startSSHD(t *testing.T, sshdPath, dir, hostKey, authorizedKeys string, extraConfig ...string) string {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		port := freePort(t)
		configPath := filepath.Join(dir, fmt.Sprintf("sshd_config_%s", port))
		config := fmt.Sprintf(`Port %s
ListenAddress 127.0.0.1
HostKey %s
PidFile %s
AuthorizedKeysFile %s
StrictModes no
UsePAM no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AllowUsers %s
`, port, hostKey, filepath.Join(dir, "sshd.pid"), authorizedKeys, currentUserName(t))
		config += strings.Join(extraConfig, "\n") + "\n"
		writeFile(t, configPath, []byte(config), 0o600)

		cmd := exec.Command(sshdPath, "-D", "-e", "-f", configPath)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start sshd: %v", err)
		}
		done := make(chan struct{})
		var waitErr error
		go func() {
			waitErr = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			if t.Failed() && stderr.Len() > 0 {
				t.Logf("sshd stderr:\n%s", stderr.String())
			}
		})

		deadline := time.Now().Add(10 * time.Second)
		for {
			if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 200*time.Millisecond); err == nil {
				_ = conn.Close()
				return port
			}
			select {
			case <-done:
				lastErr = fmt.Errorf("sshd exited: %v\n%s", waitErr, stderr.String())
			default:
			}
			if lastErr != nil {
				break
			}
			if time.Now().After(deadline) {
				lastErr = fmt.Errorf("sshd did not accept connections on 127.0.0.1:%s in 10s\n%s", port, stderr.String())
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("sshd attempt %d failed, retrying: %v", attempt+1, lastErr)
	}
	t.Fatalf("could not start sshd: %v", lastErr)
	return ""
}

// freePort returns a port that was free on 127.0.0.1 a moment ago.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	_, port, err := net.SplitHostPort(l.Addr().String())
	closeErr := l.Close()
	if err != nil {
		t.Fatalf("split listen address: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("close probe listener: %v", closeErr)
	}
	return port
}

func currentUserName(t *testing.T) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	return me.Username
}

func writeFile(t *testing.T, path string, data []byte, perm fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// withoutEnv returns env without the variable named name.
func withoutEnv(env []string, name string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// assertHostBound checks every recorded payload is a hostbound request bound to host.
func assertHostBound(t *testing.T, payloads []signedPayload, host ssh.PublicKey) {
	t.Helper()
	for _, p := range payloads {
		if p.method != MethodPublicKeyHostBound {
			t.Errorf("the client signed a %q request, want %q", p.method, MethodPublicKeyHostBound)
		}
		if !bytes.Equal(p.hostKeyBlob, host.Marshal()) {
			t.Errorf("the request is bound to host key %x, want %x", p.hostKeyBlob, host.Marshal())
		}
	}
}

// countedCall is one SignWithFlags the agent answered.
type countedCall struct {
	flags agent.SignatureFlags
	err   error
}

// countingAgent records the flags of every signature request. It overrides Serve so the protocol
// answers on the wrapper, and the override is seen.
type countingAgent struct {
	*Agent
	mu    sync.Mutex
	calls []countedCall
}

func (c *countingAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	sig, err := c.Agent.SignWithFlags(key, data, flags)
	c.mu.Lock()
	c.calls = append(c.calls, countedCall{flags: flags, err: err})
	c.mu.Unlock()
	return sig, err
}

func (c *countingAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return c.SignWithFlags(key, data, 0)
}

func (c *countingAgent) Serve(ctx context.Context, socketPath string) error {
	return c.serve(ctx, socketPath, c)
}

func (c *countingAgent) snapshot() []countedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]countedCall(nil), c.calls...)
}
