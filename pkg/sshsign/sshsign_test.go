package sshsign

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// writeNegativeVectors makes TestNegativeVectors write testdata/userauth_negative_vectors.json.
var writeNegativeVectors = flag.Bool("write-negative-vectors", false,
	"write testdata/userauth_negative_vectors.json from the parser's refusal table")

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

// negativeVector is one payload ParseUserauthRequest must refuse, and the field its ParseError
// names. The file is shared with the platform's TypeScript port.
type negativeVector struct {
	Name       string `json:"name"`
	DataBase64 string `json:"dataBase64"`
	Field      string `json:"field"`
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

// readNegativeVectors loads testdata/userauth_negative_vectors.json.
func readNegativeVectors() ([]negativeVector, error) {
	b, err := os.ReadFile(filepath.Join("testdata", "userauth_negative_vectors.json"))
	if err != nil {
		return nil, err
	}
	var vs []negativeVector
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

// marshalFields writes requestFields in SSH wire order.
func marshalFields(f requestFields) []byte {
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

// parseErrorField returns the Field of the *ParseError err names, or "" if err is not one.
func parseErrorField(err error) string {
	var pe *ParseError
	if errors.As(err, &pe) {
		return pe.Field
	}
	return ""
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
			var hostKey ssh.PublicKey
			if v.Method == MethodPublicKeyHostBound {
				hostKeyBlob, err := base64.StdEncoding.DecodeString(v.HostKeyBlobBase64)
				if err != nil {
					t.Fatalf("vector host key blob: %v", err)
				}
				if !bytes.Equal(req.HostKeyBlob, hostKeyBlob) {
					t.Error("request host key blob does not match the vector's")
				}
				hostKey, err = ssh.ParsePublicKey(hostKeyBlob)
				if err != nil {
					t.Fatalf("vector host key: %v", err)
				}
			}
			if err := req.Check(req.User, key, req.Alg, hostKey); err != nil {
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
			req, err := ParseUserauthRequest(marshalFields(tc.fields))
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

// refusalCase is one payload the parser must refuse.
type refusalCase struct {
	name string
	data []byte
	// field is the ParseError.Field the parser must name.
	field string
}

// refusalCases returns the payloads ParseUserauthRequest must refuse, with a valid request for
// the same key as the base of every mutation.
func refusalCases(key testKey, hostKey ssh.PublicKey) []refusalCase {
	base := publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)

	mutate := func(f func(*requestFields)) requestFields {
		f2 := base
		f(&f2)
		return f2
	}

	return []refusalCase{
		{
			name:  "session id 15",
			data:  marshalFields(mutate(func(f *requestFields) { f.SessionID = bytes.Repeat([]byte{1}, 15) })),
			field: "session identifier",
		},
		{
			name:  "session id 65",
			data:  marshalFields(mutate(func(f *requestFields) { f.SessionID = bytes.Repeat([]byte{1}, 65) })),
			field: "session identifier",
		},
		{
			name:  "wrong message",
			data:  marshalFields(mutate(func(f *requestFields) { f.Msg = 51 })),
			field: "message type",
		},
		{
			name:  "empty user",
			data:  marshalFields(mutate(func(f *requestFields) { f.User = "" })),
			field: "user name",
		},
		{
			name:  "long user",
			data:  marshalFields(mutate(func(f *requestFields) { f.User = strings.Repeat("a", 65) })),
			field: "user name",
		},
		{
			name:  "unprintable user",
			data:  marshalFields(mutate(func(f *requestFields) { f.User = "us\x00er" })),
			field: "user name",
		},
		{
			name:  "wrong service",
			data:  marshalFields(mutate(func(f *requestFields) { f.Service = "ssh-userauth" })),
			field: "service name",
		},
		{
			name:  "unknown method",
			data:  marshalFields(mutate(func(f *requestFields) { f.Method = "password" })),
			field: "method",
		},
		{
			name:  "signature boolean false",
			data:  marshalFields(mutate(func(f *requestFields) { f.HasSig = 0 })),
			field: "signature-present boolean",
		},
		{
			name:  "signature boolean 2",
			data:  marshalFields(mutate(func(f *requestFields) { f.HasSig = 2 })),
			field: "signature-present boolean",
		},
		{
			name:  "legacy ssh-rsa algorithm",
			data:  marshalFields(mutate(func(f *requestFields) { f.Alg = ssh.KeyAlgoRSA })),
			field: "public key algorithm",
		},
		{
			name:  "key blob not RSA",
			data:  marshalFields(mutate(func(f *requestFields) { f.KeyBlob = hostKey.Marshal() })),
			field: "public key blob",
		},
		{
			name:  "key blob garbage",
			data:  marshalFields(mutate(func(f *requestFields) { f.KeyBlob = []byte("not a key") })),
			field: "public key blob",
		},
		{
			name: "key blob with trailing bytes",
			data: marshalFields(mutate(func(f *requestFields) {
				f.KeyBlob = append(append([]byte(nil), key.pub.Marshal()...), 0)
			})),
			field: "public key blob",
		},
		{
			name: "hostbound without host key",
			data: marshalFields(func() requestFields {
				f := hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA256)
				f.OmitHostKey = true
				return f
			}()),
			field: "server host key blob",
		},
		{
			name: "hostbound with garbage host key",
			data: marshalFields(func() requestFields {
				f := hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA256)
				f.HostKeyBlob = []byte("not a key")
				return f
			}()),
			field: "server host key blob",
		},
		{
			name: "host key blob with trailing bytes",
			data: marshalFields(func() requestFields {
				f := hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA256)
				f.HostKeyBlob = append(append([]byte(nil), hostKey.Marshal()...), 0)
				return f
			}()),
			field: "server host key blob",
		},
		{
			name:  "trailing byte",
			data:  append(marshalFields(base), 0),
			field: "trailing data",
		},
		{
			name:  "host key after a plain publickey request",
			data:  append(marshalFields(base), appendString(nil, hostKey.Marshal())...),
			field: "trailing data",
		},
		{
			name:  "jwt",
			data:  []byte("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2ln"),
			field: "session identifier",
		},
		{
			name:  "empty",
			data:  nil,
			field: "session identifier",
		},
		{
			name:  "over the size cap",
			data:  bytes.Repeat([]byte{0}, MaxUserauthLen+1),
			field: "data",
		},
	}
}

func TestParseUserauthRequestRefuses(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	for _, tc := range refusalCases(key, hostKey) {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseUserauthRequest(tc.data)
			if err == nil {
				t.Fatalf("accepted: %+v", req)
			}
			if got := parseErrorField(err); got != tc.field {
				t.Errorf("error %q names field %q, want %q", err, got, tc.field)
			}
		})
	}
}

func TestParseUserauthRequestMaxLen(t *testing.T) {
	key := newTestKey(t)
	data := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	if _, err := ParseUserauthRequest(data); err != nil {
		t.Fatalf("the test request is not accepted: %v", err)
	}
	// A valid request padded to exactly the cap is still refused for its trailing bytes, not for
	// its size; one byte more is refused before parsing.
	atCap := append(append([]byte(nil), data...), make([]byte, MaxUserauthLen-len(data))...)
	if _, err := ParseUserauthRequest(atCap); err == nil || parseErrorField(err) != "trailing data" {
		t.Fatalf("request at the size cap: %v, want a trailing data error", err)
	}
	overCap := append(atCap, 0)
	if _, err := ParseUserauthRequest(overCap); err == nil || parseErrorField(err) != "data" {
		t.Fatalf("request over the size cap: %v, want a data size error", err)
	}
}

func TestNegativeVectors(t *testing.T) {
	vs, err := readNegativeVectors()
	if *writeNegativeVectors {
		key := newTestKey(t)
		hostKey := newEd25519Key(t)
		var out []negativeVector
		for _, tc := range refusalCases(key, hostKey) {
			out = append(out, negativeVector{
				Name:       strings.ReplaceAll(tc.name, " ", "-"),
				DataBase64: base64.StdEncoding.EncodeToString(tc.data),
				Field:      tc.field,
			})
		}
		positives, rerr := readVectors()
		if rerr != nil {
			t.Fatalf("read vectors: %v", rerr)
		}
		if len(positives) == 0 {
			t.Fatal("the vectors file is empty")
		}
		first, rerr := base64.StdEncoding.DecodeString(positives[0].DataBase64)
		if rerr != nil {
			t.Fatalf("vector data: %v", rerr)
		}
		for i := 0; i < len(first); i += 7 {
			req, perr := ParseUserauthRequest(first[:i])
			if perr == nil {
				t.Fatalf("prefix of %d bytes accepted: %+v", i, req)
			}
			out = append(out, negativeVector{
				Name:       fmt.Sprintf("truncated-%d", i),
				DataBase64: base64.StdEncoding.EncodeToString(first[:i]),
				Field:      parseErrorField(perr),
			})
		}
		b, merr := json.MarshalIndent(out, "", "  ")
		if merr != nil {
			t.Fatalf("marshal negative vectors: %v", merr)
		}
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatalf("create testdata: %v", err)
		}
		if err := os.WriteFile(filepath.Join("testdata", "userauth_negative_vectors.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write negative vectors: %v", err)
		}
		t.Logf("wrote %d negative vectors", len(out))
		vs, err = out, nil
	}
	if err != nil {
		t.Fatalf("read negative vectors (run go test -run TestNegativeVectors -args -write-negative-vectors first): %v", err)
	}
	if len(vs) == 0 {
		t.Fatal("the negative vectors file is empty")
	}
	for _, v := range vs {
		t.Run(v.Name, func(t *testing.T) {
			data, err := base64.StdEncoding.DecodeString(v.DataBase64)
			if err != nil {
				t.Fatalf("vector data: %v", err)
			}
			if v.Field == "" {
				t.Fatalf("vector has no field")
			}
			req, err := ParseUserauthRequest(data)
			if err == nil {
				t.Fatalf("accepted: %+v", req)
			}
			if got := parseErrorField(err); got != v.Field {
				t.Errorf("error %q names field %q, want %q", err, got, v.Field)
			}
		})
	}
}

func TestParseUserauthRequestTruncated(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	for _, data := range [][]byte{
		marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)),
		marshalFields(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA512)),
	} {
		for i := range data {
			prefix := data[:i]
			req, err := ParseUserauthRequest(prefix)
			if err == nil {
				t.Fatalf("prefix of %d bytes accepted: %+v", i, req)
			}
			if parseErrorField(err) == "" {
				t.Fatalf("prefix of %d bytes: error %q is not a ParseError with a field", i, err)
			}
		}
	}
}

func TestCheck(t *testing.T) {
	key := newTestKey(t)
	other := newTestKey(t)
	hostKey := newEd25519Key(t)
	otherHostKey := newEd25519Key(t)

	plain, err := ParseUserauthRequest(marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)))
	if err != nil {
		t.Fatalf("ParseUserauthRequest: %v", err)
	}
	bound, err := ParseUserauthRequest(marshalFields(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA256)))
	if err != nil {
		t.Fatalf("ParseUserauthRequest: %v", err)
	}

	for _, tc := range []struct {
		name    string
		req     *UserauthRequest
		user    string
		key     ssh.PublicKey
		alg     string
		hostKey ssh.PublicKey
	}{
		{"plain, no pinned host key", plain, "testuser", key.pub, ssh.KeyAlgoRSASHA256, nil},
		{"hostbound, no pinned host key", bound, "testuser", key.pub, ssh.KeyAlgoRSASHA256, nil},
		{"hostbound, pinned host key", bound, "testuser", key.pub, ssh.KeyAlgoRSASHA256, hostKey},
		{"plain, pinned host key (sshd before 8.9)", plain, "testuser", key.pub, ssh.KeyAlgoRSASHA256, hostKey},
	} {
		if err := tc.req.Check(tc.user, tc.key, tc.alg, tc.hostKey); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"user", plain.Check("mallory", key.pub, ssh.KeyAlgoRSASHA256, nil), "user name"},
		{"key", plain.Check("testuser", other.pub, ssh.KeyAlgoRSASHA256, nil), "public key blob"},
		{"alg", plain.Check("testuser", key.pub, ssh.KeyAlgoRSASHA512, nil), "public key algorithm"},
		{"nil key", plain.Check("testuser", nil, ssh.KeyAlgoRSASHA256, nil), "public key"},
		{"wrong host key", bound.Check("testuser", key.pub, ssh.KeyAlgoRSASHA256, otherHostKey), "server host key blob"},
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
		payload := marshalFields(publickeyFields(key.pub, tc.alg))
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

// TestAgentSignHostKey checks that a pinned host key is enforced before signing.
func TestAgentSignHostKey(t *testing.T) {
	key := newTestKey(t)
	hostKey := newEd25519Key(t)
	otherHostKey := newEd25519Key(t)
	sign := func(_ context.Context, _ ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
		return key.signer.(ssh.AlgorithmSigner).SignWithAlgorithm(rand.Reader, data, alg)
	}

	pinned := New([]Key{{Public: key.pub, HostKey: hostKey}}, sign)
	unpinned := New([]Key{{Public: key.pub}}, sign)

	good := marshalFields(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA256))
	if _, err := pinned.SignWithFlags(key.pub, good, agent.SignatureFlagRsaSha256); err != nil {
		t.Fatalf("pinned host key refused its own hostbound request: %v", err)
	}
	if _, err := unpinned.SignWithFlags(key.pub, good, agent.SignatureFlagRsaSha256); err != nil {
		t.Fatalf("agent without a pinned host key refused a hostbound request: %v", err)
	}

	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"wrong host key", marshalFields(hostboundFields(key.pub, otherHostKey, ssh.KeyAlgoRSASHA256)), "host key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sig, err := pinned.SignWithFlags(key.pub, tc.data, agent.SignatureFlagRsaSha256); err == nil {
				t.Fatalf("accepted: %+v", sig)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}

	// A plain publickey request is accepted with or without a pinned host key: an older device
	// sshd (before OpenSSH 8.9) sends it.
	plain := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	if _, err := unpinned.SignWithFlags(key.pub, plain, agent.SignatureFlagRsaSha256); err != nil {
		t.Errorf("agent without a pinned host key refused a plain publickey request: %v", err)
	}
	if _, err := pinned.SignWithFlags(key.pub, plain, agent.SignatureFlagRsaSha256); err != nil {
		t.Errorf("agent with a pinned host key refused a plain publickey request: %v", err)
	}
}

// TestAgentSignVerifiesPlatformSignature checks that the agent refuses a signature that does not
// verify with the listed key, or that is not in the requested format.
func TestAgentSignVerifiesPlatformSignature(t *testing.T) {
	key := newTestKey(t)
	other := newTestKey(t)
	payload := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	otherSigner := other.signer.(ssh.AlgorithmSigner)
	keySigner := key.signer.(ssh.AlgorithmSigner)

	for _, tc := range []struct {
		name string
		sign SignFunc
		want string
	}{
		{
			name: "signature by another key",
			sign: func(_ context.Context, _ ssh.PublicKey, data []byte, alg string) (*ssh.Signature, error) {
				return otherSigner.SignWithAlgorithm(rand.Reader, data, alg)
			},
			want: "does not verify",
		},
		{
			name: "wrong format",
			sign: func(_ context.Context, _ ssh.PublicKey, data []byte, _ string) (*ssh.Signature, error) {
				return keySigner.SignWithAlgorithm(rand.Reader, data, ssh.KeyAlgoRSASHA512)
			},
			want: "format",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New([]Key{{Public: key.pub}}, tc.sign)
			if sig, err := a.SignWithFlags(key.pub, payload, agent.SignatureFlagRsaSha256); err == nil {
				t.Fatalf("accepted: %+v", sig)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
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
	sha256 := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	sha512 := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA512))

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
		{"other key in request", key.pub, marshalFields(publickeyFields(other.pub, ssh.KeyAlgoRSASHA256)), agent.SignatureFlagRsaSha256, "public key blob"},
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

func TestServeRefusesSymlinkDir(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	socket := filepath.Join(link, "agent.sock")
	err := New(nil, nil).Serve(context.Background(), socket)
	if err == nil {
		t.Fatal("Serve listened through a symlinked directory")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("error %q does not say the directory is a symlink", err)
	}
	if _, statErr := os.Lstat(socket); !errors.Is(statErr, os.ErrNotExist) {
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

	waitForSocket(t, socket)

	fi, err := os.Lstat(socket)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("socket mode %v is not a unix socket", fi.Mode())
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

// waitForSocket waits until path exists.
func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("agent socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakeConn is a net.Conn whose Close is recorded.
type fakeConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func newFakeConn() (*fakeConn, net.Conn) {
	c1, c2 := net.Pipe()
	f := &fakeConn{Conn: c1, closed: make(chan struct{})}
	return f, c2
}

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// fakeListener serves queued connections and then err.
type fakeListener struct {
	mu      sync.Mutex
	conns   []net.Conn
	err     error
	accepts int
	closed  chan struct{}
	once    sync.Once
}

func (l *fakeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accepts++
	if len(l.conns) > 0 {
		c := l.conns[0]
		l.conns = l.conns[1:]
		return c, nil
	}
	return nil, l.err
}

func (l *fakeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *fakeListener) Addr() net.Addr { return fakeAddr("fake") }

type fakeAddr string

func (fakeAddr) Network() string  { return "fake" }
func (a fakeAddr) String() string { return string(a) }

// temporaryError is a net.Error a temporary failure reports.
type temporaryError struct{ timeout bool }

func (temporaryError) Error() string   { return "temporary" }
func (t temporaryError) Timeout() bool { return t.timeout }
func (temporaryError) Temporary() bool { return true }

// TestServeAcceptError checks that a permanent accept error closes the listener and every open
// connection, and comes back from Serve.
func TestServeAcceptError(t *testing.T) {
	fc, other := newFakeConn()
	permanent := errors.New("broken listener")
	ln := &fakeListener{conns: []net.Conn{fc}, err: permanent, closed: make(chan struct{})}

	a := New(nil, nil)
	errc := make(chan error, 1)
	go func() { errc <- a.acceptLoop(context.Background(), ln, filepath.Join(t.TempDir(), "absent.sock"), a) }()

	select {
	case err := <-errc:
		if !errors.Is(err, permanent) {
			t.Errorf("Serve returned %v, want the accept error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after a permanent accept error")
	}
	select {
	case <-ln.closed:
	default:
		t.Error("Serve did not close the listener")
	}
	select {
	case <-fc.closed:
	default:
		t.Error("Serve did not close the open connection")
	}
	_ = other.Close()
}

// TestServeAcceptTemporaryErrorRetried checks that a temporary accept error is retried, not fatal.
func TestServeAcceptTemporaryErrorRetried(t *testing.T) {
	ln := &retryListener{closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	a := New(nil, nil)
	errc := make(chan error, 1)
	go func() { errc <- a.acceptLoop(ctx, ln, filepath.Join(t.TempDir(), "absent.sock"), a) }()

	deadline := time.Now().Add(5 * time.Second)
	for ln.accepts() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("accept was called %d times, want it retried", ln.accepts())
		}
		time.Sleep(5 * time.Millisecond)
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
}

// retryListener always fails temporarily.
type retryListener struct {
	mu     sync.Mutex
	n      int
	closed chan struct{}
	once   sync.Once
}

func (l *retryListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	l.n++
	l.mu.Unlock()
	return nil, temporaryError{}
}

func (l *retryListener) accepts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

func (l *retryListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *retryListener) Addr() net.Addr { return fakeAddr("fake") }

// TestServeCancelCancelsSign checks that cancelling Serve's context cancels signing in flight.
func TestServeCancelCancelsSign(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	key := newTestKey(t)
	entered := make(chan struct{}, 1)
	a := New([]Key{{Public: key.pub}}, func(ctx context.Context, _ ssh.PublicKey, _ []byte, _ string) (*ssh.Signature, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	socket := filepath.Join(dir, "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- a.Serve(ctx, socket) }()
	waitForSocket(t, socket)

	payload := marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256))
	signErr := make(chan error, 1)
	go func() {
		_, err := a.SignWithFlags(key.pub, payload, agent.SignatureFlagRsaSha256)
		signErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the SignFunc was never called")
	}

	cancel()
	select {
	case err := <-signErr:
		if err == nil {
			t.Fatal("SignWithFlags succeeded after Serve's context was canceled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SignWithFlags did not return after Serve's context was canceled")
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its context was canceled")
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
	f.Add(marshalFields(publickeyFields(key.pub, ssh.KeyAlgoRSASHA256)))
	hostKey := newEd25519Key(f)
	f.Add(marshalFields(hostboundFields(key.pub, hostKey, ssh.KeyAlgoRSASHA512)))

	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := ParseUserauthRequest(data)
		if err != nil {
			return
		}
		pub, err := ssh.ParsePublicKey(req.KeyBlob)
		if err != nil {
			t.Fatalf("accepted an unparseable key blob: %v", err)
		}
		if err := req.Check(req.User, pub, req.Alg, nil); err != nil {
			t.Fatalf("accepted a request its own Check refuses: %v", err)
		}
		if req.Method == MethodPublicKeyHostBound {
			if _, err := ssh.ParsePublicKey(req.HostKeyBlob); err != nil {
				t.Fatalf("accepted an unparseable host key blob: %v", err)
			}
		}
		if got := marshalRequest(req); !bytes.Equal(got, data) {
			t.Fatalf("re-encoded request %x, want the input %x", got, data)
		}
	})
}
