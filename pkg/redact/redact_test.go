package redact

import (
	"strings"
	"testing"
)

func TestTextRedactsSecrets(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		secret string
		want   string
	}{
		{
			name:   "bot key",
			in:     "key=tbk1.abcdef0123456789_XYZ ok",
			secret: "tbk1.abcdef0123456789_XYZ",
			want:   "key=[REDACTED] ok",
		},
		{
			name:   "replay token",
			in:     "tok tbx_1234567890abcdef done",
			secret: "tbx_1234567890abcdef",
			want:   "tok [REDACTED] done",
		},
		{
			name:   "task token",
			in:     "Authorization: Bearer tbt_0123456789abcdef0123456789abcdef",
			secret: "tbt_0123456789abcdef0123456789abcdef",
			want:   "Authorization: Bearer [REDACTED]",
		},
		{
			name:   "device grant",
			in:     "grant tbg_deadbeef123456",
			secret: "tbg_deadbeef123456",
			want:   "grant [REDACTED]",
		},
		{
			name:   "anthropic key",
			in:     "x-api-key: sk-ant-api03-abcdefghijklmnop",
			secret: "sk-ant-api03-abcdefghijklmnop",
			want:   "x-api-key: [REDACTED]",
		},
		{
			name:   "aws key",
			in:     "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE",
			secret: "AKIAIOSFODNN7EXAMPLE",
			want:   "AWS_ACCESS_KEY_ID=[REDACTED]",
		},
		{
			name:   "github token",
			in:     "token ghp_0123456789abcdef0123456789abcdef0123",
			secret: "ghp_0123456789abcdef0123456789abcdef0123",
			want:   "token [REDACTED]",
		},
		{
			name:   "bearer generic",
			in:     "bearer someVerySecretToken123456",
			secret: "someVerySecretToken123456",
			want:   "bearer [REDACTED]",
		},
		{
			name:   "jwt",
			in:     "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyMTIzIn0.signature_payload_12345",
			secret: "signature_payload_12345",
			want:   "[REDACTED]",
		},
		{
			name:   "pem key",
			in:     "before\n-----BEGIN OPENSSH PRIVATE KEY-----\nabc123\ndef456\n-----END OPENSSH PRIVATE KEY-----\nafter",
			secret: "abc123",
			want:   "before\n[REDACTED]\nafter",
		},
		{
			name:   "truncated pem key",
			in:     "before\n-----BEGIN RSA PRIVATE KEY-----\nabc123\ndef456",
			secret: "abc123",
			want:   "before\n[REDACTED]",
		},
		{
			name:   "glued url-encoded bot key",
			in:     "url=%22tbk1.abcdef0123456789_XYZ%22",
			secret: "tbk1.abcdef0123456789_XYZ",
			want:   "url=%22[REDACTED]%22",
		},
		{
			name:   "prefixed task token",
			in:     "KEY_tbt_0123456789abcdef0123456789abcdef done",
			secret: "tbt_0123456789abcdef0123456789abcdef",
			want:   "KEY_[REDACTED] done",
		},
		{
			name:   "basic auth",
			in:     "Authorization: Basic dXNlcjpwYXNzMTIzNA==",
			secret: "dXNlcjpwYXNzMTIzNA==",
			want:   "Authorization: Basic [REDACTED]",
		},
		{
			name:   "basic auth letters only",
			in:     "Authorization: Basic dXNlcjpwYXNz",
			secret: "dXNlcjpwYXNz",
			want:   "Authorization: Basic [REDACTED]",
		},
		{
			name:   "json authorization basic preserves closing quote",
			in:     `{"Authorization":"Basic dXNlcjpwYXNzMTIzNA=="}`,
			secret: "dXNlcjpwYXNzMTIzNA==",
			want:   `{"Authorization":"Basic [REDACTED]"}`,
		},
		{
			name:   "yaml authorization basic preserves closing quote",
			in:     `authorization: "Basic dXNlcjpwYXNz"`,
			secret: "dXNlcjpwYXNz",
			want:   `authorization: "Basic [REDACTED]"`,
		},
		{
			name:   "single-quoted authorization basic preserves closing quote",
			in:     `'authorization:basic X'`,
			secret: "X",
			want:   `'authorization:basic [REDACTED]'`,
		},
		{
			name:   "bare basic base64",
			in:     "hdr Basic dXNlcjpwYXNzMTIzNA== ok",
			secret: "dXNlcjpwYXNzMTIzNA==",
			want:   "hdr Basic [REDACTED] ok",
		},
		{
			name:   "bearer short in authorization header",
			in:     "Authorization: Bearer secretpass1",
			secret: "secretpass1",
			want:   "Authorization: Bearer [REDACTED]",
		},
		{
			name:   "bare bearer with trailing digit",
			in:     "token bearer secretpass1 ok",
			secret: "secretpass1",
			want:   "token bearer [REDACTED] ok",
		},
		{
			name:   "quoted bearer token in authorization header",
			in:     `Authorization: Bearer "secrettoken123"`,
			secret: "secrettoken123",
			want:   `Authorization: Bearer "[REDACTED]"`,
		},
		{
			name:   "short bare basic mixed case base64",
			in:     "hdr Basic dXNlcjpwYXNz ok",
			secret: "dXNlcjpwYXNz",
			want:   "hdr Basic [REDACTED] ok",
		},
		{
			name:   "aws secret key",
			in:     "aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY ok",
			secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			want:   "aws_secret_access_key=[REDACTED] ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.in)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("secret leaked in %q", got)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTextLeavesBenignContentAlone(t *testing.T) {
	cases := []string{
		"pod teknoir-desktop-abc123 Running in namespace teknoir-demo (exit 0)",
		"The API uses bearer authentication for requests and basic logging.",
		"Uses basic configuration-management without auth headers.",
		"Enable basic authentication/authorization on the proxy.",
		"Basic TitleCase heading stays intact.",
	}
	for _, in := range cases {
		if got := Text(in); got != in {
			t.Fatalf("benign text changed: got %q, want %q", got, in)
		}
		if got := string(Bytes([]byte(in))); got != in {
			t.Fatalf("Bytes changed benign text: got %q, want %q", got, in)
		}
	}
}
