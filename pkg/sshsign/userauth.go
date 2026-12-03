package sshsign

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// The wire constants of a signable user authentication request.
const (
	// UserauthRequestMessage is SSH_MSG_USERAUTH_REQUEST (RFC 4252 section 5).
	UserauthRequestMessage = 50

	// MethodPublicKey and MethodPublicKeyHostBound are the only user authentication methods an
	// agent may be asked to sign. The hostbound method is OpenSSH's
	// "publickey-hostbound-v00@openssh.com": it carries the server host key too, so the signature
	// is bound to the server the client actually reached.
	MethodPublicKey          = "publickey"
	MethodPublicKeyHostBound = "publickey-hostbound-v00@openssh.com"

	// serviceConnection is the only service an ssh client authenticates for.
	serviceConnection = "ssh-connection"

	// The bounds on the session identifier and the user name. OpenSSH hashes at least 16 bytes of
	// key exchange into the session identifier and uses 32 in practice; 64 is far above any value
	// it produces, and a shorter identifier than 16 could not have come from a real SSH handshake.
	minSessionIDLen = 16
	maxSessionIDLen = 64
	maxUserNameLen  = 64
)

// UserauthRequest is the part of an SSH user authentication request that an agent is asked to
// sign. ssh builds the data it hands the agent as the session identifier string followed by the
// SSH_MSG_USERAUTH_REQUEST packet without the signature (OpenSSH PROTOCOL.agent, "SSH_AGENTC_
// SIGN_REQUEST" and PROTOCOL, "publickey-hostbound-v00@openssh.com").
//
// The byte slices alias the data given to [ParseUserauthRequest]; copy them if they must outlive
// it.
type UserauthRequest struct {
	// SessionID is the SSH session identifier the request belongs to.
	SessionID []byte

	// User is the user name the client asks to authenticate as.
	User string

	// Service is the service name; ParseUserauthRequest only accepts "ssh-connection".
	Service string

	// Method is MethodPublicKey or MethodPublicKeyHostBound.
	Method string

	// Alg is the public key algorithm of the signature: ssh.KeyAlgoRSASHA256 or
	// ssh.KeyAlgoRSASHA512.
	Alg string

	// KeyBlob is the client's public key, as ssh marshals it.
	KeyBlob []byte

	// HostKeyBlob is the server host key the client reached. It is set only for the hostbound
	// method and nil otherwise.
	HostKeyBlob []byte
}

// ParseUserauthRequest reads the data an ssh client asks an agent to sign in a user
// authentication. It accepts exactly RFC 4252 section 7's publickey request with a non-empty
// signature field, or OpenSSH's publickey-hostbound-v00@openssh.com variant, and nothing else: no
// other message, user, service, method, algorithm or trailing byte. Every malformed input is an
// error naming the field that is wrong; no input makes it panic.
func ParseUserauthRequest(data []byte) (*UserauthRequest, error) {
	p := parser{b: data}

	sessionID, err := p.string("session identifier")
	if err != nil {
		return nil, err
	}
	if len(sessionID) < minSessionIDLen || len(sessionID) > maxSessionIDLen {
		return nil, fmt.Errorf("session identifier: length %d is outside %d..%d",
			len(sessionID), minSessionIDLen, maxSessionIDLen)
	}

	msg, err := p.byte("message type")
	if err != nil {
		return nil, err
	}
	if msg != UserauthRequestMessage {
		return nil, fmt.Errorf("message type: %d, want %d (SSH_MSG_USERAUTH_REQUEST)",
			msg, UserauthRequestMessage)
	}

	user, err := p.string("user name")
	if err != nil {
		return nil, err
	}
	if len(user) == 0 || len(user) > maxUserNameLen {
		return nil, fmt.Errorf("user name: length %d is outside 1..%d", len(user), maxUserNameLen)
	}
	for _, c := range user {
		if c < 0x20 || c > 0x7e {
			return nil, fmt.Errorf("user name: byte %#02x is not printable ASCII", c)
		}
	}

	service, err := p.string("service name")
	if err != nil {
		return nil, err
	}
	if string(service) != serviceConnection {
		return nil, fmt.Errorf("service name: %q, want %q", service, serviceConnection)
	}

	method, err := p.string("method")
	if err != nil {
		return nil, err
	}
	switch string(method) {
	case MethodPublicKey, MethodPublicKeyHostBound:
	default:
		return nil, fmt.Errorf("method: %q, want %q or %q", method, MethodPublicKey, MethodPublicKeyHostBound)
	}

	hasSig, err := p.byte("signature-present boolean")
	if err != nil {
		return nil, err
	}
	// RFC 4252 section 7: the agent signs only the second request, the one that carries the
	// signature field. A query with FALSE asks whether a key would be accepted, not for a
	// signature.
	if hasSig != 1 {
		return nil, fmt.Errorf("signature-present boolean: %d, want 1", hasSig)
	}

	alg, err := p.string("public key algorithm")
	if err != nil {
		return nil, err
	}
	switch string(alg) {
	case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
	default:
		return nil, fmt.Errorf("public key algorithm: %q, want %q or %q",
			alg, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512)
	}

	keyBlob, err := p.string("public key blob")
	if err != nil {
		return nil, err
	}
	key, err := ssh.ParsePublicKey(keyBlob)
	if err != nil {
		return nil, fmt.Errorf("public key blob: %w", err)
	}
	if key.Type() != ssh.KeyAlgoRSA {
		return nil, fmt.Errorf("public key blob: key type %q, want %q", key.Type(), ssh.KeyAlgoRSA)
	}
	if !bytes.Equal(key.Marshal(), keyBlob) {
		return nil, fmt.Errorf("public key blob: not the canonical encoding of the %s key", key.Type())
	}

	var hostKeyBlob []byte
	if string(method) == MethodPublicKeyHostBound {
		hostKeyBlob, err = p.string("server host key blob")
		if err != nil {
			return nil, err
		}
		hostKey, err := ssh.ParsePublicKey(hostKeyBlob)
		if err != nil {
			return nil, fmt.Errorf("server host key blob: %w", err)
		}
		if !bytes.Equal(hostKey.Marshal(), hostKeyBlob) {
			return nil, fmt.Errorf("server host key blob: not the canonical encoding of the %s key", hostKey.Type())
		}
	}

	if p.off != len(p.b) {
		return nil, fmt.Errorf("trailing data: %d bytes after the request", len(p.b)-p.off)
	}

	return &UserauthRequest{
		SessionID:   sessionID,
		User:        string(user),
		Service:     string(service),
		Method:      string(method),
		Alg:         string(alg),
		KeyBlob:     keyBlob,
		HostKeyBlob: hostKeyBlob,
	}, nil
}

// Check reports whether r is a user authentication request by user, with key and signature
// algorithm alg. The agent calls it before signing, and the platform must call it again with the
// device's key and the algorithm it is about to use.
func (r *UserauthRequest) Check(user string, key ssh.PublicKey, alg string) error {
	if r.User != user {
		return fmt.Errorf("user name: %q does not match %q", r.User, user)
	}
	if key == nil {
		return fmt.Errorf("public key: nil key")
	}
	return r.checkKey(key.Marshal(), alg)
}

// checkKey checks the key blob and algorithm, the parts that do not depend on the user the
// platform would authenticate. The agent uses it when it does not know the user.
func (r *UserauthRequest) checkKey(keyBlob []byte, alg string) error {
	if r.Alg != alg {
		return fmt.Errorf("public key algorithm: %q does not match %q", r.Alg, alg)
	}
	if !bytes.Equal(r.KeyBlob, keyBlob) {
		return fmt.Errorf("public key blob: does not match the signing key")
	}
	return nil
}

// parser reads SSH wire values (RFC 4251 section 5) from a byte slice. Every read is bounded by
// the data left, so no input can make it panic.
type parser struct {
	b   []byte
	off int
}

// byte reads one byte.
func (p *parser) byte(field string) (byte, error) {
	if p.off >= len(p.b) {
		return 0, fmt.Errorf("%s: truncated", field)
	}
	v := p.b[p.off]
	p.off++
	return v, nil
}

// string reads a uint32 big-endian length followed by that many bytes.
func (p *parser) string(field string) ([]byte, error) {
	if len(p.b)-p.off < 4 {
		return nil, fmt.Errorf("%s: truncated before the length", field)
	}
	n := binary.BigEndian.Uint32(p.b[p.off:])
	p.off += 4
	if uint64(n) > uint64(len(p.b)-p.off) {
		return nil, fmt.Errorf("%s: length %d exceeds the %d bytes left", field, n, len(p.b)-p.off)
	}
	s := p.b[p.off : p.off+int(n)]
	p.off += int(n)
	return s, nil
}
