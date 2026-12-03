// Package sshsign is the ssh-agent side of remote signing: it lets an OpenSSH client on a
// TeknoirBot's computer authenticate with a device's key without the private key ever leaving the
// platform.
//
// The [Agent] lists a device's public key and, when the client asks it to sign a user
// authentication request, forwards the exact request to a [SignFunc]. The platform running the
// SignFunc checks the request is what it claims to be (an SSH user authentication for that
// device, with a SHA-2 RSA algorithm) and signs it with the key it keeps.
//
// Only RSA keys are supported, and only with rsa-sha2-256 and rsa-sha2-512: the legacy SHA-1
// ssh-rsa signature is refused.
package sshsign

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// signTimeout bounds one call to the SignFunc. A platform that cannot answer in 20 s fails the
// authentication rather than hanging the client.
const signTimeout = 20 * time.Second

// The backoff of the accept loop after a temporary error: start here, double, cap.
const (
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

// SignFunc signs data with the private half of pub using algorithm alg, which is
// ssh.KeyAlgoRSASHA256 ("rsa-sha2-256") or ssh.KeyAlgoRSASHA512 ("rsa-sha2-512"). data is the
// exact byte string the client asked the agent to sign; the platform must check it with
// [ParseUserauthRequest] and [UserauthRequest.Check] before signing.
type SignFunc func(ctx context.Context, pub ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error)

// Key is one public key the agent lists.
type Key struct {
	// Public is the device's public key.
	Public ssh.PublicKey
	// HostKey is the server host key the client must have reached. When set, only a
	// publickey-hostbound-v00@openssh.com request bound to it is signed; when nil either method
	// is accepted.
	HostKey ssh.PublicKey
	// Comment is shown by the client next to the key.
	Comment string
}

// Agent is an ssh-agent that holds no private keys: it lists the public keys it was given and
// signs through its SignFunc. It implements [agent.ExtendedAgent] and is safe for concurrent use.
type Agent struct {
	keys  []Key
	blobs [][]byte
	sign  SignFunc

	// baseCtx is the context [Agent.Serve] is running under; sign contexts derive from it, so
	// cancelling Serve's context cancels in-flight signing. It is nil until Serve starts.
	baseCtxMu sync.Mutex
	baseCtx   context.Context
}

var _ agent.ExtendedAgent = (*Agent)(nil)

// New returns an agent listing keys and signing through sign. Keys with a nil Public are
// dropped. sign is called for every signature the agent produces.
func New(keys []Key, sign SignFunc) *Agent {
	a := &Agent{sign: sign}
	for _, k := range keys {
		if k.Public == nil {
			continue
		}
		a.keys = append(a.keys, k)
		a.blobs = append(a.blobs, k.Public.Marshal())
	}
	return a
}

// errNoKeys is what every operation an agent with no private keys cannot do returns.
var errNoKeys = errors.New("sshsign: this agent holds no keys")

// List returns the public keys the agent holds.
func (a *Agent) List() ([]*agent.Key, error) {
	keys := make([]*agent.Key, len(a.keys))
	for i, k := range a.keys {
		keys[i] = &agent.Key{
			Format:  k.Public.Type(),
			Blob:    a.blobs[i],
			Comment: k.Comment,
		}
	}
	return keys, nil
}

// Sign signs data with key. Like an ssh-agent, it refuses the legacy ssh-rsa (SHA-1) request:
// see [Agent.SignWithFlags].
func (a *Agent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}

// SignWithFlags signs data with key, which must be one of the keys the agent lists and must be an
// RSA key. flags selects the signature algorithm: [agent.SignatureFlagRsaSha256] or
// [agent.SignatureFlagRsaSha512]. No flags (the legacy SHA-1 ssh-rsa signature) and any other
// flags are refused.
//
// Before signing, SignWithFlags checks that data is a well-formed SSH user authentication request
// for key, the selected algorithm and, if the key has one, its pinned host key. The platform
// checks it again; refusing it here makes a misuse loud. After signing it checks the platform's
// signature verifies with the listed public key under the selected algorithm.
func (a *Agent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	if key == nil {
		return nil, fmt.Errorf("sshsign: sign: nil key")
	}
	i := a.indexOf(key.Marshal())
	if i < 0 {
		return nil, fmt.Errorf("sshsign: sign: %s key is not listed by this agent", key.Type())
	}
	if a.keys[i].Public.Type() != ssh.KeyAlgoRSA {
		return nil, fmt.Errorf("sshsign: sign: %s is not an RSA key", a.keys[i].Public.Type())
	}

	var alg string
	switch flags {
	case agent.SignatureFlagRsaSha256:
		alg = ssh.KeyAlgoRSASHA256
	case agent.SignatureFlagRsaSha512:
		alg = ssh.KeyAlgoRSASHA512
	case 0:
		return nil, errors.New("sshsign: sign: refusing a legacy ssh-rsa (SHA-1) signature")
	default:
		return nil, fmt.Errorf("sshsign: sign: unsupported flags %d", uint32(flags))
	}

	req, err := ParseUserauthRequest(data)
	if err != nil {
		return nil, fmt.Errorf("sshsign: sign: data is not an SSH user authentication request: %w", err)
	}
	if err := req.checkKey(a.blobs[i], alg); err != nil {
		return nil, fmt.Errorf("sshsign: sign: request does not match the key and algorithm: %w", err)
	}
	if err := req.checkHostKey(a.keys[i].HostKey); err != nil {
		return nil, fmt.Errorf("sshsign: sign: request does not match the host key: %w", err)
	}

	if a.sign == nil {
		return nil, errors.New("sshsign: sign: no signer")
	}
	ctx, cancel := context.WithTimeout(a.signContext(), signTimeout)
	defer cancel()
	sig, err := a.sign(ctx, a.keys[i].Public, data, alg)
	if err != nil {
		return nil, fmt.Errorf("sshsign: sign: %w", err)
	}
	if sig == nil {
		return nil, errors.New("sshsign: sign: signer returned no signature")
	}
	if sig.Format != alg {
		return nil, fmt.Errorf("sshsign: sign: the platform signed with format %q, want %q", sig.Format, alg)
	}
	if err := a.keys[i].Public.Verify(data, sig); err != nil {
		return nil, fmt.Errorf("sshsign: sign: the platform's signature does not verify: %w", err)
	}
	return sig, nil
}

// signContext returns the context sign calls derive from: Serve's, or context.Background when
// Serve is not in use.
func (a *Agent) signContext() context.Context {
	a.baseCtxMu.Lock()
	defer a.baseCtxMu.Unlock()
	if a.baseCtx == nil {
		return context.Background()
	}
	return a.baseCtx
}

// setBaseContext records ctx as the context sign calls derive from.
func (a *Agent) setBaseContext(ctx context.Context) {
	a.baseCtxMu.Lock()
	defer a.baseCtxMu.Unlock()
	a.baseCtx = ctx
}

// Add is refused: the agent holds no private key to add.
func (a *Agent) Add(agent.AddedKey) error { return errNoKeys }

// Remove is refused: the agent holds no private key to remove.
func (a *Agent) Remove(ssh.PublicKey) error { return errNoKeys }

// RemoveAll is refused: the agent holds no private key to remove.
func (a *Agent) RemoveAll() error { return errNoKeys }

// Lock is refused: there is nothing to lock.
func (a *Agent) Lock([]byte) error { return errNoKeys }

// Unlock is refused: there is nothing to unlock.
func (a *Agent) Unlock([]byte) error { return errNoKeys }

// Signers is refused: an ssh.Signer would need the private key.
func (a *Agent) Signers() ([]ssh.Signer, error) { return nil, errNoKeys }

// Extension refuses every agent extension, including session-bind@openssh.com and
// publickey-hostbound-v00@openssh.com. The OpenSSH client tolerates the refusal: the end-to-end
// test signs in with the system ssh through this agent.
func (a *Agent) Extension(string, []byte) ([]byte, error) {
	return nil, agent.ErrExtensionUnsupported
}

// Serve listens on the unix socket socketPath and answers the ssh-agent protocol until ctx is
// done. The socket's directory must be a real directory (not a symlink), owned by the current
// user, with no group or other permission bits, or Serve returns an error without listening: any
// process that can connect to the socket can ask for signatures. The socket is created with mode
// 0600 and checked before Serve accepts anything, and removed when Serve returns, which is nil
// after ctx is canceled. Cancelling ctx also cancels signing in flight.
func (a *Agent) Serve(ctx context.Context, socketPath string) error {
	return a.serve(ctx, socketPath, a)
}

// serve is Serve for handler: it does the path checks and listening, then answers on handler. The
// end-to-end test uses it to observe the calls the protocol makes.
func (a *Agent) serve(ctx context.Context, socketPath string, handler agent.ExtendedAgent) error {
	dir := filepath.Dir(socketPath)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sshsign: agent socket directory: %w", err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sshsign: agent socket directory %s is a symlink, want a real directory", dir)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("sshsign: agent socket directory %s is not a directory", dir)
	}
	if uid, ok := fileOwnerUID(dirInfo); ok && int(uid) != os.Getuid() {
		return fmt.Errorf("sshsign: agent socket directory %s is owned by uid %d, want %d", dir, uid, os.Getuid())
	}
	if perm := dirInfo.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("sshsign: agent socket directory %s is reachable by group or others (mode %04o, want 0700)", dir, perm)
	}

	a.setBaseContext(ctx)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("sshsign: listen on agent socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return fmt.Errorf("sshsign: agent socket permissions: %w", err)
	}
	// Check that the directory and the socket are still the ones checked above: nothing may have
	// swapped the directory for a symlink or replaced the socket while listening.
	if err := checkSocketPath(dir, socketPath, dirInfo); err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return err
	}

	return a.acceptLoop(ctx, ln, socketPath, handler)
}

// acceptLoop answers the ssh-agent protocol on ln with handler until ctx is done or accepting
// fails permanently.
func (a *Agent) acceptLoop(ctx context.Context, ln net.Listener, socketPath string, handler agent.ExtendedAgent) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns = make(map[net.Conn]struct{})
	)

	closeAll := func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			_ = c.Close()
		}
	}
	go func() {
		<-ctx.Done()
		closeAll()
	}()

	backoff := acceptBackoffMin
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				closeAll()
				wg.Wait()
				if rmErr := os.Remove(socketPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return fmt.Errorf("sshsign: remove agent socket: %w", rmErr)
				}
				return nil
			}
			var nerr net.Error
			if errors.As(err, &nerr) && (nerr.Timeout() || nerr.Temporary()) { //nolint:staticcheck // Temporary is what a refused unix connection reports
				select {
				case <-ctx.Done():
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, acceptBackoffMax)
				continue
			}
			closeAll()
			wg.Wait()
			if rmErr := os.Remove(socketPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return fmt.Errorf("sshsign: accept on agent socket: %w (removing the agent socket: %v)", err, rmErr)
			}
			return fmt.Errorf("sshsign: accept on agent socket: %w", err)
		}
		backoff = acceptBackoffMin
		mu.Lock()
		if ctx.Err() != nil {
			mu.Unlock()
			_ = conn.Close()
			continue
		}
		conns[conn] = struct{}{}
		mu.Unlock()

		wg.Add(1)
		go func(conn net.Conn) {
			defer wg.Done()
			defer func() {
				mu.Lock()
				delete(conns, conn)
				mu.Unlock()
				_ = conn.Close()
			}()
			// A client that hangs up ends ServeAgent with an I/O error; that is normal.
			_ = agent.ServeAgent(handler, conn)
		}(conn)
	}
}

// checkSocketPath checks that dir is still the directory whose Lstat result is dirInfo and that
// socketPath is a socket of the current user with mode 0600.
func checkSocketPath(dir, socketPath string, dirInfo os.FileInfo) error {
	nowInfo, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sshsign: agent socket directory: %w", err)
	}
	if !os.SameFile(dirInfo, nowInfo) {
		return fmt.Errorf("sshsign: agent socket directory %s changed while listening", dir)
	}
	sockInfo, err := os.Lstat(socketPath)
	if err != nil {
		return fmt.Errorf("sshsign: agent socket: %w", err)
	}
	if sockInfo.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("sshsign: agent socket %s is not a socket (mode %v)", socketPath, sockInfo.Mode())
	}
	if uid, ok := fileOwnerUID(sockInfo); ok && int(uid) != os.Getuid() {
		return fmt.Errorf("sshsign: agent socket %s is owned by uid %d, want %d", socketPath, uid, os.Getuid())
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		return fmt.Errorf("sshsign: agent socket %s has mode %04o, want 0600", socketPath, perm)
	}
	return nil
}

// indexOf returns the index of the key with blob, or -1.
func (a *Agent) indexOf(blob []byte) int {
	for i, b := range a.blobs {
		if bytes.Equal(b, blob) {
			return i
		}
	}
	return -1
}
