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

	// MaxUserauthLen bounds the data ParseUserauthRequest reads. A real request is well under a
	// kilobyte; the limit keeps a hostile client from making the parser, or the platform's port of
	// it, work on an arbitrarily large buffer.
	MaxUserauthLen = 16 << 10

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

// ParseError is the error ParseUserauthRequest returns for a payload it refuses. Field names the
// part of the request that is wrong ("method", "public key blob", "trailing data", ...); it is
// stable, unlike Msg, and test vectors and other parsers key on it.
type ParseError struct {
	// Field is the name of the field the parser refused.
	Field string
	// Msg explains what is wrong with the field.
	Msg string
}

// Error implements error.
func (e *ParseError) Error() string { return e.Field + ": " + e.Msg }

// fieldError returns the ParseError for field.
func fieldError(field, format string, args ...any) *ParseError {
	return &ParseError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

// ParseUserauthRequest reads the data an ssh client asks an agent to sign in a user
// authentication. It accepts exactly RFC 4252 section 7's publickey request with a non-empty
// signature field, or OpenSSH's publickey-hostbound-v00@openssh.com variant, and nothing else: no
// other message, user, service, method, algorithm or trailing byte. Every refusal is a
// [*ParseError] naming the field that is wrong; no input makes it panic.
func ParseUserauthRequest(data []byte) (*UserauthRequest, error) {
	if len(data) > MaxUserauthLen {
		return nil, fieldError("data", "length %d exceeds the %d-byte maximum", len(data), MaxUserauthLen)
	}
	p := parser{b: data}

	sessionID, err := p.string("session identifier")
	if err != nil {
		return nil, err
	}
	if len(sessionID) < minSessionIDLen || len(sessionID) > maxSessionIDLen {
		return nil, fieldError("session identifier", "length %d is outside %d..%d",
			len(sessionID), minSessionIDLen, maxSessionIDLen)
	}

	msg, err := p.byte("message type")
	if err != nil {
		return nil, err
	}
	if msg != UserauthRequestMessage {
		return nil, fieldError("message type", "%d, want %d (SSH_MSG_USERAUTH_REQUEST)",
			msg, UserauthRequestMessage)
	}

	user, err := p.string("user name")
	if err != nil {
		return nil, err
	}
	if len(user) == 0 || len(user) > maxUserNameLen {
		return nil, fieldError("user name", "length %d is outside 1..%d", len(user), maxUserNameLen)
	}
	for _, c := range user {
		if c < 0x20 || c > 0x7e {
			return nil, fieldError("user name", "byte %#02x is not printable ASCII", c)
		}
	}

	service, err := p.string("service name")
	if err != nil {
		return nil, err
	}
	if string(service) != serviceConnection {
		return nil, fieldError("service name", "%q, want %q", service, serviceConnection)
	}

	method, err := p.string("method")
	if err != nil {
		return nil, err
	}
	switch string(method) {
	case MethodPublicKey, MethodPublicKeyHostBound:
	default:
		return nil, fieldError("method", "%q, want %q or %q",
			method, MethodPublicKey, MethodPublicKeyHostBound)
	}

	hasSig, err := p.byte("signature-present boolean")
	if err != nil {
		return nil, err
	}
	// RFC 4252 section 7: the agent signs only the second request, the one that carries the
	// signature field. A query with FALSE asks whether a key would be accepted, not for a
	// signature.
	if hasSig != 1 {
		return nil, fieldError("signature-present boolean", "%d, want 1", hasSig)
	}

	alg, err := p.string("public key algorithm")
	if err != nil {
		return nil, err
	}
	switch string(alg) {
	case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
	default:
		return nil, fieldError("public key algorithm", "%q, want %q or %q",
			alg, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512)
	}

	keyBlob, err := p.string("public key blob")
	if err != nil {
		return nil, err
	}
	key, err := ssh.ParsePublicKey(keyBlob)
	if err != nil {
		return nil, fieldError("public key blob", "%v", err)
	}
	if key.Type() != ssh.KeyAlgoRSA {
		return nil, fieldError("public key blob", "key type %q, want %q", key.Type(), ssh.KeyAlgoRSA)
	}
	if !bytes.Equal(key.Marshal(), keyBlob) {
		return nil, fieldError("public key blob", "not the canonical encoding of the %s key", key.Type())
	}

	var hostKeyBlob []byte
	if string(method) == MethodPublicKeyHostBound {
		hostKeyBlob, err = p.string("server host key blob")
		if err != nil {
			return nil, err
		}
		hostKey, err := ssh.ParsePublicKey(hostKeyBlob)
		if err != nil {
			return nil, fieldError("server host key blob", "%v", err)
		}
		if !bytes.Equal(hostKey.Marshal(), hostKeyBlob) {
			return nil, fieldError("server host key blob",
				"not the canonical encoding of the %s key", hostKey.Type())
		}
	}

	if p.off != len(p.b) {
		return nil, fieldError("trailing data", "%d bytes after the request", len(p.b)-p.off)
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

// MarshalRequest writes r in the wire form [ParseUserauthRequest] reads, so that a request it
// accepted round-trips byte for byte. It is unexported: only the parser and its tests need a
// canonical encoder.
func marshalRequest(r *UserauthRequest) []byte {
	var b []byte
	b = appendString(b, r.SessionID)
	b = append(b, UserauthRequestMessage)
	b = appendString(b, []byte(r.User))
	b = appendString(b, []byte(r.Service))
	b = appendString(b, []byte(r.Method))
	b = append(b, 1)
	b = appendString(b, []byte(r.Alg))
	b = appendString(b, r.KeyBlob)
	if r.Method == MethodPublicKeyHostBound {
		b = appendString(b, r.HostKeyBlob)
	}
	return b
}

// appendString appends an SSH string (RFC 4251 section 5) holding s.
func appendString(b, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// Check reports whether r is a user authentication request by user, with key and signature
// algorithm alg, and (when hostKey is not nil) bound to the server host key hostKey. The agent
// calls it before signing, and the platform must call it again with the device's key, the
// algorithm it is about to use, and the host key it expects.
//
// A pinned hostKey requires the hostbound method: a plain publickey request does not name a
// server, so it cannot be checked against one. With no hostKey both methods are accepted: devices
// running OpenSSH older than 8.9 send plain publickey.
func (r *UserauthRequest) Check(user string, key ssh.PublicKey, alg string, hostKey ssh.PublicKey) error {
	if r.User != user {
		return fmt.Errorf("user name: %q does not match %q", r.User, user)
	}
	if key == nil {
		return fmt.Errorf("public key: nil key")
	}
	if err := r.checkKey(key.Marshal(), alg); err != nil {
		return err
	}
	return r.checkHostKey(hostKey)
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

// checkHostKey checks a hostbound request is bound to hostKey. A plain publickey request is always
// accepted: a device on OpenSSH before 8.9 (Ubuntu 20.04 ships 8.2) cannot send the hostbound
// method, and a plain signature only logs in to a server that trusts this device's own key. A nil
// hostKey accepts either method with any host key.
func (r *UserauthRequest) checkHostKey(hostKey ssh.PublicKey) error {
	if hostKey == nil || r.Method != MethodPublicKeyHostBound {
		return nil
	}
	if !bytes.Equal(r.HostKeyBlob, hostKey.Marshal()) {
		return fmt.Errorf("server host key blob: does not match the pinned host key")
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
		return 0, fieldError(field, "truncated")
	}
	v := p.b[p.off]
	p.off++
	return v, nil
}

// string reads a uint32 big-endian length followed by that many bytes.
func (p *parser) string(field string) ([]byte, error) {
	if len(p.b)-p.off < 4 {
		return nil, fieldError(field, "truncated before the length")
	}
	n := binary.BigEndian.Uint32(p.b[p.off:])
	p.off += 4
	if uint64(n) > uint64(len(p.b)-p.off) {
		return nil, fieldError(field, "length %d exceeds the %d bytes left", n, len(p.b)-p.off)
	}
	s := p.b[p.off : p.off+int(n)]
	p.off += int(n)
	return s, nil
}
