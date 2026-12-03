package sshsign

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// vector is one payload recorded from the real OpenSSH client, as openssh_test.go writes it.
type vector struct {
	Name              string `json:"name"`
	Alg               string `json:"alg"`
	Method            string `json:"method"`
	User              string `json:"user"`
	SessionIDLen      int    `json:"sessionIdLen"`
	DataBase64        string `json:"dataBase64"`
	KeyBlobBase64     string `json:"keyBlobBase64"`
	HostKeyBlobBase64 string `json:"hostKeyBlobBase64"`
}

// readVectors loads testdata/userauth_vectors.json.
func readVectors() ([]vector, error) {
	b, err := os.ReadFile(filepath.Join("testdata", "userauth_vectors.json"))
	if err != nil {
		return nil, err
	}
	var vs []vector
	if err := json.Unmarshal(b, &vs); err != nil {
		return nil, err
	}
	return vs, nil
}

// testKey is an RSA key an agent lists in the tests.
type testKey struct {
	priv   *rsa.PrivateKey
	pub    ssh.PublicKey
	signer ssh.Signer
}

func newTestKey(t testing.TB) testKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return testKey{priv: priv, pub: signer.PublicKey(), signer: signer}
}

func newEd25519Key(t testing.TB) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ed25519 public key: %v", err)
	}
	return key
}

// testSessionID is a plausible 32-byte SSH session identifier.
var testSessionID = bytes.Repeat([]byte{0x42}, 32)

// requestFields are the fields of a user authentication request, one per test can vary.
type requestFields struct {
	SessionID   []byte
	Msg         byte
	User        string
	Service     string
	Method      string
	HasSig      byte
	Alg         string
	KeyBlob     []byte
	HostKeyBlob []byte
	OmitHostKey bool
}

// publickeyFields returns a valid publickey request for key.
func publickeyFields(k ssh.PublicKey, alg string) requestFields {
	return requestFields{
		SessionID: testSessionID,
		Msg:       UserauthRequestMessage,
		User:      "testuser",
		Service:   "ssh-connection",
		Method:    MethodPublicKey,
		HasSig:    1,
		Alg:       alg,
		KeyBlob:   k.Marshal(),
	}
}

// hostboundFields returns a valid hostbound publickey request for key and hostKey.
func hostboundFields(k, hostKey ssh.PublicKey, alg string) requestFields {
	f := publickeyFields(k, alg)
	f.Method = MethodPublicKeyHostBound
	f.HostKeyBlob = hostKey.Marshal()
	return f
}

// marshalRequest writes requestFields in SSH wire order.
func marshalRequest(f requestFields) []byte {
	var b []byte
	b = appendString(b, f.SessionID)
	b = append(b, f.Msg)
	b = appendString(b, []byte(f.User))
	b = appendString(b, []byte(f.Service))
	b = appendString(b, []byte(f.Method))
	b = append(b, f.HasSig)
	b = appendString(b, []byte(f.Alg))
	b = appendString(b, f.KeyBlob)
	if f.Method == MethodPublicKeyHostBound && !f.OmitHostKey {
		b = appendString(b, f.HostKeyBlob)
	}
	return b
}

func appendString(b, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

func TestUserauthVectors(t *testing.T) {
	vs, err := readVectors()
	if err != nil {
		t.Fatalf("read vectors (run go test -run TestOpenSSH -args -write-vectors first): %v", err)
	}
	if len(vs) == 0 {
		t.Fatal("the vectors file is empty")
	}
	for _, v := range vs {
		t.Run(v.Name, func(t *testing.T) {
			data, err := base64.StdEncoding.DecodeString(v.DataBase64)
			if err != nil {
				t.Fatalf("vector data: %v", err)
			}
			req, err := ParseUserauthRequest(data)
			if err != nil {
				t.Fatalf("ParseUserauthRequest: %v", err)
			}
			if req.Alg != v.Alg {
				t.Errorf("alg %q, want %q", req.Alg, v.Alg)
			}
			if req.Method != v.Method {
				t.Errorf("method %q, want %q", req.Method, v.Method)
			}
			if req.User != v.User {
				t.Errorf("user %q, want %q", req.User, v.User)
			}
			if len(req.SessionID) != v.SessionIDLen {
				t.Errorf("session id length %d, want %d", len(req.SessionID), v.SessionIDLen)
			}
			keyBlob, err := base64.StdEncoding.DecodeString(v.KeyBlobBase64)
			if err != nil {
				t.Fatalf("vector key blob: %v", err)
			}
			if !bytes.Equal(req.KeyBlob, keyBlob) {
				t.Error("request key blob does not match the vector's")
			}
			key, err := ssh.ParsePublicKey(req.KeyBlob)
			if err != nil {
				t.Fatalf("vector key: %v", err)
			}
			if key.Type() != ssh.KeyAlgoRSA {
				t.Errorf("vector key type %q, want %q", key.Type(), ssh.KeyAlgoRSA)
			}
			if v.Method == MethodPublicKeyHostBound {
				hostKeyBlob, err := base64.StdEncoding.DecodeString(v.HostKeyBlobBase64)
				if err != nil {
					t.Fatalf("vector host key blob: %v", err)
				}
				if !bytes.Equal(req.HostKeyBlob, hostKeyBlob) {
					t.Error("request host key blob does not match the vector's")
				}
			}
			if err := req.Check(req.User, key, req.Alg); err != nil {
				t.Errorf("Check on a recorded request: %v", err)
			}
		})
	}
}

func TestParseUserauthRequest(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	alg := ssh.KeyAlgoRSASHA256

	for _, tc := range []struct {
		name   string
		fields requestFields
	}{
		{"publickey", publickeyFields(key.pub, alg)},
		{"hostbound", hostboundFields(key.pub, hostKey, alg)},
		{"sha512", publickeyFields(key.pub, ssh.KeyAlgoRSASHA512)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseUserauthRequest(marshalRequest(tc.fields))
			if err != nil {
				t.Fatalf("ParseUserauthRequest: %v", err)
			}
			if req.User != tc.fields.User || req.Service != tc.fields.Service ||
				req.Method != tc.fields.Method || req.Alg != tc.fields.Alg {
				t.Errorf("parsed %+v, want %+v", req, tc.fields)
			}
			if !bytes.Equal(req.SessionID, tc.fields.SessionID) {
				t.Error("session id does not match")
			}
			if !bytes.Equal(req.KeyBlob, key.pub.Marshal()) {
				t.Error("key blob does not match")
			}
			if tc.fields.Method == MethodPublicKeyHostBound {
				if !bytes.Equal(req.HostKeyBlob, hostKey.Marshal()) {
					t.Error("host key blob does not match")
				}
			} else if req.HostKeyBlob != nil {
				t.Error("publickey request has a host key blob")
			}
		})
	}
}

func TestParseUserauthRequestRefuses(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	alg := ssh.KeyAlgoRSASHA256
	base := publickeyFields(key.pub, alg)

	mutate := func(f func(*requestFields)) requestFields {
		f2 := base
		f(&f2)
		return f2
	}

	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{
			name: "session id 15",
			data: marshalRequest(mutate(func(f *requestFields) { f.SessionID = bytes.Repeat([]byte{1}, 15) })),
			want: "session identifier",
		},
		{
			name: "session id 65",
			data: marshalRequest(mutate(func(f *requestFields) { f.SessionID = bytes.Repeat([]byte{1}, 65) })),
			want: "session identifier",
		},
		{
			name: "wrong message",
			data: marshalRequest(mutate(func(f *requestFields) { f.Msg = 51 })),
			want: "message type",
		},
		{
			name: "empty user",
			data: marshalRequest(mutate(func(f *requestFields) { f.User = "" })),
			want: "user name",
		},
		{
			name: "long user",
			data: marshalRequest(mutate(func(f *requestFields) { f.User = strings.Repeat("a", 65) })),
			want: "user name",
		},
		{
			name: "unprintable user",
			data: marshalRequest(mutate(func(f *requestFields) { f.User = "us\x00er" })),
			want: "user name",
		},
		{
			name: "wrong service",
			data: marshalRequest(mutate(func(f *requestFields) { f.Service = "ssh-userauth" })),
			want: "service name",
		},
		{
			name: "unknown method",
			data: marshalRequest(mutate(func(f *requestFields) { f.Method = "password" })),
			want: "method",
		},
		{
			name: "signature boolean false",
			data: marshalRequest(mutate(func(f *requestFields) { f.HasSig = 0 })),
			want: "signature-present boolean",
		},
		{
			name: "signature boolean 2",
			data: marshalRequest(mutate(func(f *requestFields) { f.HasSig = 2 })),
			want: "signature-present boolean",
		},
		{
			name: "legacy ssh-rsa algorithm",
			data: marshalRequest(mutate(func(f *requestFields) { f.Alg = ssh.KeyAlgoRSA })),
			want: "public key algorithm",
		},
		{
			name: "key blob not RSA",
			data: marshalRequest(mutate(func(f *requestFields) { f.KeyBlob = hostKey.Marshal() })),
			want: "public key blob",
		},
		{
			name: "key blob garbage",
			data: marshalRequest(mutate(func(f *requestFields) { f.KeyBlob = []byte("not a key") })),
			want: "public key blob",
		},
		{
			name: "key blob with trailing bytes",
			data: marshalRequest(mutate(func(f *requestFields) {
				f.KeyBlob = append(append([]byte(nil), key.pub.Marshal()...), 0)
			})),
			want: "public key blob",
		},
		{
			name: "hostbound without host key",
			data: marshalRequest(func() requestFields {
				f := hostboundFields(key.pub, hostKey, alg)
				f.OmitHostKey = true
				return f
			}()),
			want: "server host key blob",
		},
		{
			name: "hostbound with garbage host key",
			data: marshalRequest(func() requestFields {
				f := hostboundFields(key.pub, hostKey, alg)
				f.HostKeyBlob = []byte("not a key")
				return f
			}()),
			want: "server host key blob",
		},
		{
			name: "host key blob with trailing bytes",
			data: marshalRequest(func() requestFields {
				f := hostboundFields(key.pub, hostKey, alg)
				f.HostKeyBlob = append(append([]byte(nil), hostKey.Marshal()...), 0)
				return f
			}()),
			want: "server host key blob",
		},
		{
			name: "trailing byte",
			data: append(marshalRequest(base), 0),
			want: "trailing data",
		},
		{
			name: "host key after a plain publickey request",
			data: append(marshalRequest(base), appendString(nil, hostKey.Marshal())...),
			want: "trailing data",
		},
		{
			name: "jwt",
			data: []byte("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2ln"),
			want: "session identifier",
		},
		{
			name: "empty",
			data: nil,
			want: "session identifier",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseUserauthRequest(tc.data)
			if err == nil {
				t.Fatalf("accepted %s: %+v", tc.name, req)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

func TestParseUserauthRequestTruncated(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	for _, data := range [][]byte{
		marshalRequest(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)),
		marshalRequest(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA512)),
	} {
		for i := range data {
			prefix := data[:i]
			if req, err := ParseUserauthRequest(prefix); err == nil {
				t.Fatalf("prefix of %d bytes accepted: %+v", i, req)
			}
		}
	}
}

func TestCheck(t *testing.T) {
	key := newTestKey(t)
	other := newTestKey(t)
	data := marshalRequest(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	req, err := ParseUserauthRequest(data)
	if err != nil {
		t.Fatalf("ParseUserauthRequest: %v", err)
	}
	if err := req.Check("testuser", key.pub, ssh.KeyAlgoRSASHA256); err != nil {
		t.Errorf("Check on its own request: %v", err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"user", req.Check("mallory", key.pub, ssh.KeyAlgoRSASHA256), "user name"},
		{"key", req.Check("testuser", other.pub, ssh.KeyAlgoRSASHA256), "public key blob"},
		{"alg", req.Check("testuser", key.pub, ssh.KeyAlgoRSASHA512), "public key algorithm"},
		{"nil key", req.Check("testuser", nil, ssh.KeyAlgoRSASHA256), "public key"},
	} {
		if tc.err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		if !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("%s: error %q does not name %q", tc.name, tc.err, tc.want)
		}
	}
}

func TestAgentList(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	a := New([]Key{
		{Public: key.pub, Comment: "device"},
		{Public: hostKey, Comment: "other"},
	}, nil)
	keys, err := a.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("List returned %d keys, want 2", len(keys))
	}
	if keys[0].Format != ssh.KeyAlgoRSA || keys[0].Comment != "device" {
		t.Errorf("first key %+v", keys[0])
	}
	if !bytes.Equal(keys[0].Blob, key.pub.Marshal()) {
		t.Error("first key blob does not match")
	}
	if keys[1].Format != ssh.KeyAlgoED25519 || keys[1].Comment != "other" {
		t.Errorf("second key %+v", keys[1])
	}
	if a.indexOf([]byte("other")) != -1 {
		t.Error("indexOf found a key it does not hold")
	}
}

func TestAgentSign(t *testing.T) {
	key := newTestKey(t)
	var (
		gotAlg  string
		gotData []byte
		calls   int
	)
	sign := func(_ context.Context, pub ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
		calls++
		if !bytes.Equal(pub.Marshal(), key.pub.Marshal()) {
			t.Error("signer got the wrong key")
		}
		gotAlg, gotData = alg, append([]byte(nil), data...)
		return key.signer.(ssh.AlgorithmSigner).SignWithAlgorithm(rand.Reader, data, alg)
	}
	a := New([]Key{{Public: key.pub, Comment: "device"}}, sign)

	for _, tc := range []struct {
		flags agent.SignatureFlags
		alg   string
	}{
		{agent.SignatureFlagRsaSha256, ssh.KeyAlgoRSASHA256},
		{agent.SignatureFlagRsaSha512, ssh.KeyAlgoRSASHA512},
	} {
		payload := marshalRequest(publickeyFields(key.pub, tc.alg))
		sig, err := a.SignWithFlags(key.pub, payload, tc.flags)
		if err != nil {
			t.Fatalf("%s: SignWithFlags: %v", tc.alg, err)
		}
		if sig.Format != tc.alg {
			t.Errorf("signature format %q, want %q", sig.Format, tc.alg)
		}
		if err := key.pub.Verify(payload, sig); err != nil {
			t.Errorf("%s: signature does not verify: %v", tc.alg, err)
		}
		if gotAlg != tc.alg {
			t.Errorf("SignFunc got alg %q, want %q", gotAlg, tc.alg)
		}
		if !bytes.Equal(gotData, payload) {
			t.Error("SignFunc got data that is not the payload")
		}
	}
	if calls != 2 {
		t.Errorf("SignFunc called %d times, want 2", calls)
	}
}

func TestAgentRefuses(t *testing.T) {
	key := newTestKey(t)
	other := newTestKey(t)
	edKey := newEd25519Key(t)
	refuse := func(context.Context, ssh.PublicKey, []byte, string) (*ssh.Signature, error) {
		t.Error("SignFunc called for a request the agent must refuse")
		return nil, errors.New("unreachable")
	}
	a := New([]Key{{Public: key.pub}, {Public: edKey}}, refuse)
	sha256 := marshalRequest(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	sha512 := marshalRequest(publickeyFields(key.pub, ssh.KeyAlgoRSASHA512))

	for _, tc := range []struct {
		name  string
		key   ssh.PublicKey
		data  []byte
		flags agent.SignatureFlags
		want  string
	}{
		{"legacy flags", key.pub, sha256, 0, "SHA-1"},
		{"both flags", key.pub, sha256, agent.SignatureFlagRsaSha256 | agent.SignatureFlagRsaSha512, "unsupported flags"},
		{"unknown key", other.pub, sha256, agent.SignatureFlagRsaSha256, "not listed"},
		{"non-RSA key", edKey, sha256, agent.SignatureFlagRsaSha256, "not an RSA key"},
		{"garbage data", key.pub, []byte("hello"), agent.SignatureFlagRsaSha256, "user authentication"},
		{"jwt data", key.pub, []byte("eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln"), agent.SignatureFlagRsaSha256, "user authentication"},
		{"alg mismatch", key.pub, sha512, agent.SignatureFlagRsaSha256, "algorithm"},
		{"other key in request", key.pub, marshalRequest(publickeyFields(other.pub, ssh.KeyAlgoRSASHA256)), agent.SignatureFlagRsaSha256, "public key blob"},
		{"nil key", nil, sha256, agent.SignatureFlagRsaSha256, "nil key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sig, err := a.SignWithFlags(tc.key, tc.data, tc.flags); err == nil {
				t.Fatalf("accepted: %+v", sig)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}

	if _, err := a.Sign(key.pub, sha256); err == nil || !strings.Contains(err.Error(), "SHA-1") {
		t.Errorf("Sign with legacy ssh-rsa: %v", err)
	}

	if _, err := New([]Key{{Public: key.pub}}, nil).SignWithFlags(key.pub, sha256, agent.SignatureFlagRsaSha256); err == nil {
		t.Error("accepted a missing SignFunc")
	}
}

func TestAgentControlRefused(t *testing.T) {
	key := newTestKey(t)
	a := New([]Key{{Public: key.pub}}, nil)
	if err := a.Add(agent.AddedKey{PrivateKey: key.priv}); err == nil {
		t.Error("Add succeeded")
	}
	if err := a.Remove(key.pub); err == nil {
		t.Error("Remove succeeded")
	}
	if err := a.RemoveAll(); err == nil {
		t.Error("RemoveAll succeeded")
	}
	if err := a.Lock([]byte("x")); err == nil {
		t.Error("Lock succeeded")
	}
	if err := a.Unlock([]byte("x")); err == nil {
		t.Error("Unlock succeeded")
	}
	if signers, err := a.Signers(); err == nil || signers != nil {
		t.Errorf("Signers: %v, %v", signers, err)
	}
	for _, ext := range []string{"session-bind@openssh.com", "publickey-hostbound-v00@openssh.com", "anything"} {
		if res, err := a.Extension(ext, nil); !errors.Is(err, agent.ErrExtensionUnsupported) {
			t.Errorf("Extension(%q): %q, %v", ext, res, err)
		}
	}
}

func TestServeRefusesGroupReadableDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	socket := filepath.Join(dir, "agent.sock")
	err := New(nil, nil).Serve(context.Background(), socket)
	if err == nil {
		t.Fatal("Serve listened in a world-readable directory")
	}
	if !strings.Contains(err.Error(), "group or others") {
		t.Errorf("error %q does not explain the permission", err)
	}
	if _, statErr := os.Stat(socket); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("Serve left a socket behind: %v", statErr)
	}
}

func TestServe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	key := newTestKey(t)
	socket := filepath.Join(dir, "agent.sock")
	a := New([]Key{{Public: key.pub, Comment: "device"}}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- a.Serve(ctx, socket) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}

	fi, err := os.Stat(socket)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket mode %04o, want 0600", perm)
	}

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial agent: %v", err)
	}
	keys, err := agent.NewClient(conn).List()
	if closeErr := conn.Close(); closeErr != nil {
		t.Errorf("close agent connection: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("List over the socket: %v", err)
	}
	if len(keys) != 1 || !bytes.Equal(keys[0].Blob, key.pub.Marshal()) {
		t.Errorf("List over the socket returned %+v", keys)
	}

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its context was canceled")
	}
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Serve left its socket behind: %v", err)
	}
}

func FuzzParseUserauthRequest(f *testing.F) {
	if vs, err := readVectors(); err == nil {
		for _, v := range vs {
			if data, err := base64.StdEncoding.DecodeString(v.DataBase64); err == nil {
				f.Add(data)
			}
		}
	}
	key := newTestKey(f)
	f.Add(marshalRequest(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)))
	hostKey := newEd25519Key(f)
	f.Add(marshalRequest(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA512)))

	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := ParseUserauthRequest(data)
		if err != nil {
			return
		}
		pub, err := ssh.ParsePublicKey(req.KeyBlob)
		if err != nil {
			t.Fatalf("accepted an unparseable key blob: %v", err)
		}
		if err := req.Check(req.User, pub, req.Alg); err != nil {
			t.Fatalf("accepted a request its own Check refuses: %v", err)
		}
		if req.Method == MethodPublicKeyHostBound {
			if _, err := ssh.ParsePublicKey(req.HostKeyBlob); err != nil {
				t.Fatalf("accepted an unparseable host key blob: %v", err)
			}
		}
	})
}
