package api

import (
	"strings"
	"testing"
)

func TestIntent(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"empty", nil, "tnctl"},
		{"simple", []string{"robot", "disable", "scout", "--yes"}, "tnctl robot disable scout --yes"},
		{"quotes only when needed", []string{"config", "set", "scout", "notebook", "a b=c"}, `tnctl config set scout notebook "a b=c"`},
		{"a quote is quoted", []string{"chat", "scout", `say "hi"`}, `tnctl chat scout "say \"hi\""`},
		{"single quote is quoted", []string{"x", "it's"}, `tnctl x "it's"`},
		{"--set redacts its pair", []string{"config", "set", "r", "--set", "password=hunter2"}, "tnctl config set r --set password=***"},
		{"-s redacts its pair", []string{"config", "set", "r", "-s", "api_token=abc"}, "tnctl config set r -s api_token=***"},
		{"key=value arguments redact a secret key", []string{"config", "set", "r", "db.password=x", "replicas=2"}, "tnctl config set r db.password=*** replicas=2"},
		{"a secret flag redacts its value", []string{"login", "--token", "abc"}, "tnctl login --token ***"},
		{"a secret flag written with = keeps its name", []string{"login", "--client-secret=abc"}, "tnctl login --client-secret=***"},
		{"a bare secret flag changes nothing", []string{"--password"}, "tnctl --password"},
		{"control characters are dropped", []string{"a\x00b", "c\nd"}, "tnctl ab cd"},
		{"a tab needs quoting then is dropped", []string{"a\tb"}, "tnctl ab"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Intent(c.args); got != c.want {
				t.Errorf("Intent(%q) = %q, want %q", c.args, got, c.want)
			}
		})
	}
}

// A secret flag with a separate value redacts the value and leaves the rest as it is.
func TestIntentSecretFlagKeepsTheNextWord(t *testing.T) {
	want := "tnctl login --token *** --domain x"
	if got := Intent([]string{"login", "--token", "abc", "--domain", "x"}); got != want {
		t.Errorf("Intent = %q, want %q", got, want)
	}
}

// The intent is cut to 1000 bytes on a rune boundary, never inside a character.
func TestIntentCut(t *testing.T) {
	long := strings.Repeat("ä", 1000) // 2 bytes each
	got := Intent([]string{long})
	if len(got) > MaxIntentBytes {
		t.Fatalf("%d bytes, want at most %d", len(got), MaxIntentBytes)
	}
	if strings.ContainsRune(got, '�') {
		t.Error("the cut split a character")
	}
	// Every rune is a whole ä: the rest is a prefix of the original word.
	rest := strings.TrimPrefix(got, "tnctl ")
	if strings.Trim(rest, "ä") != "" {
		t.Errorf("unexpected bytes in %q", rest)
	}
	if len(rest)%2 != 0 {
		t.Errorf("the cut is inside the 2-byte chars (%d bytes)", len(rest))
	}
}

func TestIntentLongAscii(t *testing.T) {
	got := Intent([]string{strings.Repeat("a", 5000)})
	if len(got) != MaxIntentBytes {
		t.Errorf("%d bytes, want %d", len(got), MaxIntentBytes)
	}
}
