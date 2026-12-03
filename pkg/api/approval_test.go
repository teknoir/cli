package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// approvalServer is a bot API for the approval tests: it records every request's headers, answers
// the fleet routes a test registers, and serves the approvals routes from a list of answers.
type approvalServer struct {
	t    *testing.T
	mu   sync.Mutex
	reqs []*http.Request
	srv  *httptest.Server
	// fleet answers one fleet request: status and body.
	fleet func(r *http.Request) (int, string)
	// approval answers GET /council/approvals/<id>; it gets the id.
	approval func(id string) (int, string)
}

func newApprovalServer(t *testing.T) *approvalServer {
	t.Helper()
	s := &approvalServer{t: t}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Clone(context.Background()))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		if i := strings.Index(p, "/council/approvals/"); i >= 0 {
			id := p[i+len("/council/approvals/"):]
			if s.approval == nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"name":"NotFoundError","message":"no such approval"}}`))
				return
			}
			status, body := s.approval(id)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		if s.fleet == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"name":"NotFoundError","message":"no route"}}`))
			return
		}
		status, body := s.fleet(r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *approvalServer) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request{}, s.reqs...)
}

// writeKey writes a bot key file and returns its path.
func writeKey(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte("bot-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// approvalBody builds a GET approvals answer.
func approvalBody(id, state string, extra string) string {
	b := `{"id":"` + id + `","kind":"platform","state":"` + state + `","live":true,"summary":"Delete robot scout","reason":"a bot may not delete robots without an OK"`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

// setPollInterval makes approval polls fast for one test.
func fastPoll(t *testing.T) {
	t.Helper()
	old := ApprovalPollInterval
	ApprovalPollInterval = time.Millisecond
	t.Cleanup(func() { ApprovalPollInterval = old })
}

// ---- headers ----

func TestBotHeadersOnlyForBotClients(t *testing.T) {
	t.Setenv(envTurn, "trn_abc")
	t.Setenv(envClaim, "clm_123")
	t.Setenv(envMember, "coder")
	s := newApprovalServer(t)
	s.fleet = func(*http.Request) (int, string) { return 200, `[]` }

	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	if _, err := bot.Do(context.Background(), "GET", "robots", nil, nil); err != nil {
		t.Fatal(err)
	}
	person := &Fleet{Base: s.srv.URL + "/api/device/fleet/ns", Token: func(context.Context) (string, error) { return "tok", nil }}
	if _, err := person.Do(context.Background(), "GET", "robots", nil, nil); err != nil {
		t.Fatal(err)
	}

	reqs := s.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	got := reqs[0].Header
	for k, want := range map[string]string{
		"X-Teknoir-Turn": "trn_abc", "X-Teknoir-Claim": "clm_123", "X-Teknoir-Member": "coder",
	} {
		if got.Get(k) != want {
			t.Errorf("bot %s = %q, want %q", k, got.Get(k), want)
		}
	}
	if want := Intent(os.Args[1:]); got.Get("X-Teknoir-Intent") != want {
		t.Errorf("bot intent = %q, want %q", got.Get("X-Teknoir-Intent"), want)
	}
	for k := range map[string]string{"X-Teknoir-Turn": "", "X-Teknoir-Claim": "", "X-Teknoir-Member": "", "X-Teknoir-Intent": ""} {
		if v := reqs[1].Header.Get(k); v != "" {
			t.Errorf("a person's request carries %s: %q", k, v)
		}
	}
}

// A variable that does not hold the form the platform takes sends no header at all.
func TestBotHeadersOnlyWhenTheEnvMatches(t *testing.T) {
	cases := []struct {
		name                string
		turn, claim, member string
		wantT, wantC, wantM bool
	}{
		{"all bad", "abc", "clm with space", "Coder", false, false, false},
		{"turn too long", "trn_" + strings.Repeat("a", 65), "", "", false, false, false},
		{"turn with a bad char", "trn_ab.c", "", "", false, false, false},
		{"claim too long", "", strings.Repeat("a", 129), "", false, false, false},
		{"good", "trn_a-b_C", "aB_-9", "coder:v2", true, true, true},
		{"member upper case", "", "", "Coder", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envTurn, c.turn)
			t.Setenv(envClaim, c.claim)
			t.Setenv(envMember, c.member)
			h := botHeaders()
			if (h.Get("X-Teknoir-Turn") != "") != c.wantT {
				t.Errorf("turn %q sent %q", c.turn, h.Get("X-Teknoir-Turn"))
			}
			if (h.Get("X-Teknoir-Claim") != "") != c.wantC {
				t.Errorf("claim %q sent %q", c.claim, h.Get("X-Teknoir-Claim"))
			}
			if (h.Get("X-Teknoir-Member") != "") != c.wantM {
				t.Errorf("member %q sent %q", c.member, h.Get("X-Teknoir-Member"))
			}
		})
	}
}

// ---- 428 ----

const pending428 = `{"error":{"name":"ApprovalRequired","message":"a person's OK is needed"},
"approval":{"id":"apr_1","kind":"platform","state":"pending","live":true,"expiresAt":"2026-12-02T10:00:00Z",
"summary":"Delete robot scout","reason":"a bot may not delete robots alone"}}`

func TestUnknown428BodyStaysAnError(t *testing.T) {
	s := newApprovalServer(t)
	s.fleet = func(*http.Request) (int, string) {
		return http.StatusPreconditionRequired, `{"error":{"name":"Teapot"}}`
	}
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	var ae *Error
	if !errors.As(err, &ae) || ae.Status != http.StatusPreconditionRequired {
		t.Fatalf("err = %v, want a 428 *Error", err)
	}
	var ap *ApprovalPending
	if errors.As(err, &ap) {
		t.Error("a 428 without an approval became an ApprovalPending")
	}
}

func TestApprovalPendingNotLiveDoesNotPoll(t *testing.T) {
	s := newApprovalServer(t)
	s.fleet = func(*http.Request) (int, string) {
		return http.StatusPreconditionRequired, strings.Replace(pending428, `"live":true`, `"live":false`, 1)
	}
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	var ap *ApprovalPending
	if !errors.As(err, &ap) || ap.Live {
		t.Fatalf("err = %v", err)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests, want only the write", n)
	}
	if !strings.Contains(err.Error(), `Asked for the person's OK on approval apr_1: Delete robot scout. It runs when they approve it; nothing to do now.`) {
		t.Errorf("message %q", err)
	}
}

// liveWait builds a bot whose write is held and whose approval is answered by a list of reads.
func liveWait(t *testing.T, reads ...func() (int, string)) (*Fleet, *approvalServer) {
	t.Helper()
	fastPoll(t)
	// A short wait keeps a still-pending test quick: the loop ends when it is over.
	t.Setenv(envApprovalWait, "100ms")
	s := newApprovalServer(t)
	s.fleet = func(*http.Request) (int, string) { return http.StatusPreconditionRequired, pending428 }
	var mu sync.Mutex
	i := 0
	s.approval = func(string) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		k := i
		i++
		if k >= len(reads) {
			k = len(reads) - 1
		}
		return reads[k]()
	}
	return NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t)), s
}

func TestLiveWaitDoneReturnsTheStoredBody(t *testing.T) {
	bot, s := liveWait(t,
		func() (int, string) { return 200, approvalBody("apr_1", "pending", "") },
		func() (int, string) {
			return 200, approvalBody("apr_1", "done", `"result":{"status":200,"body":{"deleted":true}}`)
		},
	)
	raw, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"deleted":true}` {
		t.Errorf("raw = %s", raw)
	}
	if n := len(s.requests()); n != 3 { // the write and two reads
		t.Errorf("%d requests, want 3", n)
	}
}

// The stored body may be kept as text: its content is the response itself.
func TestLiveWaitDoneTextBody(t *testing.T) {
	bot, _ := liveWait(t, func() (int, string) {
		return 200, approvalBody("apr_1", "done", `"result":{"status":200,"body":"{\"deleted\":true}"}`)
	})
	raw, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"deleted":true}` {
		t.Errorf("raw = %s", raw)
	}
}

func TestLiveWaitFailedIsAnError(t *testing.T) {
	bot, _ := liveWait(t, func() (int, string) {
		return 200, approvalBody("apr_1", "failed", `"result":{"status":422,"body":{"error":{"name":"Invalid","message":"no such robot in your unit"}}}`)
	})
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	// A replay the platform refused is its own failure, not a fresh write's *Error: tnctl maps it
	// by its stored status and never says to log in.
	var af *ApprovalFailed
	if !errors.As(err, &af) {
		t.Fatalf("err = %v, want an *ApprovalFailed", err)
	}
	if af.Status != 422 || af.ID != "apr_1" {
		t.Errorf("status %d id %q", af.Status, af.ID)
	}
	if want := "The approved change failed: no such robot in your unit."; err.Error() != want {
		t.Errorf("message %q, want %q", err, want)
	}
}

func TestLiveWaitDeniedAndExpired(t *testing.T) {
	for _, state := range []string{"denied", "expired"} {
		t.Run(state, func(t *testing.T) {
			bot, _ := liveWait(t, func() (int, string) {
				return 200, approvalBody("apr_1", state, `"decidedBy":"a@b.c"`)
			})
			_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
			var ad *ApprovalDeclined
			if !errors.As(err, &ad) {
				t.Fatalf("err = %v, want *ApprovalDeclined", err)
			}
			if ad.State != state || ad.ID != "apr_1" {
				t.Errorf("%+v", ad)
			}
			want := "The person said no to approval apr_1 (Delete robot scout)."
			if state == "expired" {
				want = "Approval apr_1 expired before anyone answered (Delete robot scout)."
			}
			if err.Error() != want {
				t.Errorf("message %q, want %q", err, want)
			}
		})
	}
}

func TestLiveWaitStillPendingAtTimeout(t *testing.T) {
	for _, state := range []string{"pending", "approved", "executing"} {
		t.Run(state, func(t *testing.T) {
			bot, _ := liveWait(t, func() (int, string) { return 200, approvalBody("apr_1", state, "") })
			_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
			var ap *ApprovalPending
			if !errors.As(err, &ap) || !ap.Live {
				t.Fatalf("err = %v, want a live *ApprovalPending", err)
			}
			if !strings.Contains(err.Error(), `Waiting for the person's OK on approval apr_1: Delete robot scout. Run "tnctl approval wait apr_1" to keep waiting; do not run the command again.`) {
				t.Errorf("message %q", err)
			}
		})
	}
}

// TNCTL_APPROVAL_WAIT=0 does not wait: the pending approval comes back at once.
func TestApprovalWaitZeroDoesNotPoll(t *testing.T) {
	bot, s := liveWait(t, func() (int, string) { return 200, approvalBody("apr_1", "pending", "") })
	t.Setenv(envApprovalWait, "0") // after liveWait, which sets its own short wait
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	var ap *ApprovalPending
	if !errors.As(err, &ap) {
		t.Fatalf("err = %v", err)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests, want only the write", n)
	}
}

// The wait counts from the start of the process, so a process that started long ago waits not at all.
func TestApprovalWaitCountsFromProcessStart(t *testing.T) {
	fastPoll(t)
	old := ProcessStart
	ProcessStart = time.Now().Add(-2 * time.Minute)
	t.Cleanup(func() { ProcessStart = old })
	bot, _ := liveWait(t, func() (int, string) { return 200, approvalBody("apr_1", "pending", "") })
	t.Setenv(envApprovalWait, "") // the default wait, counted from the process start
	if d := approvalWait(); d != DefaultApprovalWait {
		t.Fatalf("default wait %s", d)
	}
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	var ap *ApprovalPending
	if !errors.As(err, &ap) {
		t.Fatalf("err = %v", err)
	}
}

func TestApprovalWaitFromEnv(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", DefaultApprovalWait},
		{"0", 0},
		{"30s", 30 * time.Second},
		{"1h", MaxApprovalWait},
		{"nonsense", DefaultApprovalWait},
		{"-5s", 0},
	}
	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			t.Setenv(envApprovalWait, c.env)
			if got := approvalWait(); got != c.want {
				t.Errorf("approvalWait() = %s, want %s", got, c.want)
			}
		})
	}
}

// A poll that fails with a 503 is retried; the wait ends when the approval is decided.
func TestPollRetriesAfterATransientFailure(t *testing.T) {
	bot, s := liveWait(t,
		func() (int, string) { return 503, `{"error":{"name":"Unavailable"}}` },
		func() (int, string) {
			return 200, approvalBody("apr_1", "done", `"result":{"status":200,"body":{"ok":true}}`)
		},
	)
	raw, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	if err != nil {
		t.Fatalf("a 503 ended the wait: %v", err)
	}
	if string(raw) != `{"ok":true}` {
		t.Errorf("raw = %s", raw)
	}
	if n := len(s.requests()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
}

// A 404 on the approval ends the wait at once, as the platform's own error.
func TestPoll404EndsTheWait(t *testing.T) {
	bot, s := liveWait(t, func() (int, string) {
		return 404, `{"error":{"name":"NotFoundError","message":"no such approval"}}`
	})
	_, err := bot.Do(context.Background(), "DELETE", "robots/scout", nil, nil)
	var ae *Error
	if !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("err = %v, want a 404 *Error", err)
	}
	if n := len(s.requests()); n != 2 {
		t.Errorf("%d requests, want the write and one read", n)
	}
}

func TestWaitApprovalExplicitTimeout(t *testing.T) {
	fastPoll(t)
	s := newApprovalServer(t)
	s.approval = func(string) (int, string) { return 200, approvalBody("apr_9", "denied", "") }
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	_, _, err := bot.WaitApproval(context.Background(), "apr_9", time.Second)
	var ad *ApprovalDeclined
	if !errors.As(err, &ad) || ad.State != "denied" {
		t.Fatalf("err = %v, want a denied *ApprovalDeclined", err)
	}
}

// A host approval's result keeps the command's exit code in status and its output in body (`by:
// computer`); tnctl reads them as the exit and output, and an answer that sends those itself is
// kept as it came.
func TestHostApprovalResultMapping(t *testing.T) {
	s := newApprovalServer(t)
	s.approval = func(string) (int, string) {
		return 200, `{"id":"apr_h","kind":"host","state":"done","result":{"status":3,"body":"boom\n","by":"computer"}}`
	}
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	v, _, err := bot.Approval(context.Background(), "apr_h")
	if err != nil {
		t.Fatal(err)
	}
	if v.Result == nil || v.Result.Exit == nil || *v.Result.Exit != 3 || v.Result.Output != "boom\n" {
		t.Fatalf("result %+v", v.Result)
	}

	// Exit 0 is a code too: an approval that succeeded still says "exit 0".
	s.approval = func(string) (int, string) {
		return 200, `{"id":"apr_h","kind":"host","state":"done","result":{"status":0,"body":"up\n","by":"computer"}}`
	}
	v, _, err = bot.Approval(context.Background(), "apr_h")
	if err != nil {
		t.Fatal(err)
	}
	if v.Result == nil || v.Result.Exit == nil || *v.Result.Exit != 0 || v.Result.Output != "up\n" {
		t.Fatalf("exit 0 result %+v", v.Result)
	}

	// A platform approval's status is an HTTP status, not an exit code.
	s.approval = func(string) (int, string) {
		return 200, `{"id":"apr_p","kind":"platform","state":"done","result":{"status":200,"body":{"deleted":true},"by":"hub"}}`
	}
	v, _, err = bot.Approval(context.Background(), "apr_p")
	if err != nil {
		t.Fatal(err)
	}
	if v.Result == nil || v.Result.Exit != nil || v.Result.Status != 200 {
		t.Fatalf("platform result %+v", v.Result)
	}
}

// A host approval the person approved is final: the bot's computer runs the command when it is
// asked again, so the wait ends at once with that one step.
func TestHostApprovedEndsTheWait(t *testing.T) {
	fastPoll(t)
	s := newApprovalServer(t)
	s.approval = func(string) (int, string) {
		return 200, `{"id":"apr_h","kind":"host","state":"approved","live":true}`
	}
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	_, _, err := bot.WaitApproval(context.Background(), "apr_h", time.Hour)
	var aa *ApprovalApproved
	if !errors.As(err, &aa) || aa.ID != "apr_h" {
		t.Fatalf("err = %v, want an *ApprovalApproved", err)
	}
	if want := `Approved: run the same "tnctl host run" again now; it runs once.`; err.Error() != want {
		t.Errorf("message %q, want %q", err, want)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

// A device approval's own texts: the command is the one to send again, never "approval wait".
func TestDeviceApprovalTexts(t *testing.T) {
	pending := &ApprovalPending{ID: "apr_d", Kind: "device", Live: true, Summary: "exec df -h on scout"}
	want := "Waiting for the person's OK on approval apr_d: exec df -h on scout. Run the same device command again (tnctl exec, logs, ansible, ...) to keep waiting; do not use tnctl approval wait for it."
	if got := pending.Error(); got != want {
		t.Errorf("a pending device approval = %q", got)
	}
	approved := &ApprovalApproved{ID: "apr_d", Kind: "device"}
	if got := approved.Error(); got != "Approved: run the same device command again now; it runs once." {
		t.Errorf("an approved device approval = %q", got)
	}
	// A platform write keeps its own texts.
	if got := (&ApprovalPending{ID: "apr_p", Kind: "platform", Live: true, Summary: "s"}).Error(); !strings.Contains(got, `Run "tnctl approval wait apr_p"`) {
		t.Errorf("a pending platform approval = %q", got)
	}
	// The approval view's kind reaches the pending error of a wait that runs out.
	fastPoll(t)
	s := newApprovalServer(t)
	s.approval = func(string) (int, string) {
		return 200, `{"id":"apr_d","kind":"device","state":"pending","live":true,"summary":"exec df -h on scout"}`
	}
	bot := NewBotFleet(s.srv.URL+"/api/device/bot/v1", "ns", writeKey(t))
	_, _, err := bot.WaitApproval(context.Background(), "apr_d", 30*time.Millisecond)
	var ap *ApprovalPending
	if !errors.As(err, &ap) || ap.Kind != "device" {
		t.Fatalf("err = %v, want a live device *ApprovalPending", err)
	}
	if !strings.Contains(err.Error(), "do not use tnctl approval wait for it") {
		t.Errorf("message %q", err)
	}
}

// Approval is the bot's route only.
func TestApprovalNeedsTheBotClient(t *testing.T) {
	f := &Fleet{Base: "https://x/api/device/fleet/ns", Token: func(context.Context) (string, error) { return "t", nil }}
	if _, _, err := f.Approval(context.Background(), "apr_1"); !errors.Is(err, ErrNotBotFleet) {
		t.Errorf("err = %v", err)
	}
}

// The 428 body's summary and message reach the user cleaned: no escape sequences on a terminal.
func TestApprovalPendingCleansItsText(t *testing.T) {
	p, ok := parseApprovalPending([]byte(`{"error":{"name":"ApprovalRequired","message":"m"},
"approval":{"id":"apr_1","live":false,"summary":"delete \u001b[31mred\u001b[0m"}}`))
	if !ok {
		t.Fatal("not read")
	}
	if strings.ContainsRune(p.Summary, '\x1b') {
		t.Errorf("summary keeps ESC: %q", p.Summary)
	}
	if !strings.Contains(p.Summary, "delete [31mred[0m") {
		t.Errorf("summary %q", p.Summary)
	}
}
