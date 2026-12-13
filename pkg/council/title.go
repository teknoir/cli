package council

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
)

const (
	// titleMaxPromptRunes caps how much of the person's first prompt is fed to the title call.
	titleMaxPromptRunes = 2000
	// titleMaxRunes matches the hub's 60-character limit for lead-written conversation titles.
	titleMaxRunes = 60
	// titleMaxTokens keeps the parallel title call tiny and cheap (thinking is disabled on this call).
	titleMaxTokens int64 = 24
	// titleCallTimeout bounds the optional title request so a slow or stuck call never holds a model slot long.
	titleCallTimeout = 10 * time.Second
	// titleWaitGrace is the maximum time a very fast turn waits for an in-flight title before cancelling it.
	titleWaitGrace = 500 * time.Millisecond
)

const titleSystemPrompt = "Write a short, plain-text title (3 to 7 words, single line, at most 60 characters) summarizing the user's request. Output only the title: no quotes, no markdown, no prefix."

// cutRunes returns at most n Unicode code points of s.
func cutRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// trimHeadingPrefix removes a leading Markdown ATX heading marker ("# ", "## ", ...) without
// touching issue numbers like "#42 build failure".
func trimHeadingPrefix(s string) string {
	i := 0
	for i < len(s) && s[i] == '#' {
		i++
	}
	if i > 0 && i < len(s) && s[i] == ' ' {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// cleanLeadTitle turns raw model output into one clean, single-line title of at most 60 runes,
// or "" if nothing usable remains.
func cleanLeadTitle(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	for _, candidate := range strings.Split(raw, "\n") {
		if cleaned := cleanTitleLine(candidate); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func cleanTitleLine(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(line))
	prevSpace := false
	for _, r := range line {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		// Drop Cc control chars and Cf format chars (bidi overrides, zero-width joiners/spaces).
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	// Strip optional "Title:" prefix, matching outer quotes/backticks/emphasis, and heading markers.
	for {
		prev := cleaned
		if len(cleaned) >= 6 && strings.EqualFold(cleaned[:6], "title:") {
			cleaned = strings.TrimSpace(cleaned[6:])
		}
		cleaned = trimHeadingPrefix(cleaned)
		if strings.HasPrefix(cleaned, "**") && strings.HasSuffix(cleaned, "**") && len(cleaned) >= 4 {
			inner := cleaned[2 : len(cleaned)-2]
			if !strings.Contains(inner, "**") {
				cleaned = strings.TrimSpace(inner)
			}
		}
		if strings.HasPrefix(cleaned, "__") && strings.HasSuffix(cleaned, "__") && len(cleaned) >= 4 {
			inner := cleaned[2 : len(cleaned)-2]
			if !strings.Contains(inner, "__") {
				cleaned = strings.TrimSpace(inner)
			}
		}
		if len(cleaned) >= 2 {
			first, last := cleaned[0], cleaned[len(cleaned)-1]
			if (first == '"' && last == '"') ||
				(first == '\'' && last == '\'') ||
				(first == '`' && last == '`') ||
				(first == '*' && last == '*') ||
				(first == '_' && last == '_') {
				inner := cleaned[1 : len(cleaned)-1]
				if !strings.ContainsRune(inner, rune(first)) {
					cleaned = strings.TrimSpace(inner)
				}
			}
		}
		// Strip curly quotes (“…”, ‘…’).
		firstRune, firstSize := utf8.DecodeRuneInString(cleaned)
		lastRune, lastSize := utf8.DecodeLastRuneInString(cleaned)
		if firstSize+lastSize <= len(cleaned) &&
			((firstRune == '\u201c' && lastRune == '\u201d') || (firstRune == '\u2018' && lastRune == '\u2019')) {
			cleaned = strings.TrimSpace(cleaned[firstSize : len(cleaned)-lastSize])
		}
		if cleaned == prev {
			break
		}
	}
	cleaned = strings.TrimSpace(cutRunes(cleaned, titleMaxRunes))
	return cleaned
}

// callOptional runs a best-effort non-blocking optional model call: it acquires a free model slot
// without waiting (leaving a single-slot daemon's slot solely for the turn's answer), checks the
// optional call budget only after taking a slot, and bounds the call with ctx.
func (t *turn) callOptional(ctx context.Context, req model.Request) (*anthropic.Message, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	// Never starve a single-slot daemon's route/answer call.
	if cap(t.d.slots) <= 1 {
		return nil, nil
	}
	select {
	case t.d.slots <- struct{}{}:
	default:
		return nil, nil
	}
	defer func() { <-t.d.slots }()

	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if ok, _ := t.budget.beginOptional(); !ok {
		return nil, nil
	}
	req.Turn = t.work.ID
	msg, u, err := t.d.cfg.Model.Stream(ctx, req, nil)
	t.budget.add(u)
	if err != nil && turnOverError(err) {
		t.cancel(&closedError{reason: hub.ClosedTurnClosed})
	}
	return msg, err
}

// startTitle launches one tiny parallel title call when the hub requested `wantTitle: true` on an
// interactive turn. Its input is strictly the person's own first prompt (at most 2,000 runes) —
// never history or tool output — so device data cannot steer it. Any error, slot contention,
// timeout, truncation (`max_tokens`), or budget refusal is silently ignored. The returned wait
// function must be deferred before returning from orchestrate so the goroutine always exits before
// usage is finalized and Finish is sent.
func (t *turn) startTitle() func() {
	if !t.work.WantTitle || t.council == nil || t.council.unattended() {
		return func() {}
	}
	if cap(t.d.slots) <= 1 {
		return func() {}
	}
	prompt := cutRunes(strings.TrimSpace(t.work.Prompt), titleMaxPromptRunes)
	if prompt == "" {
		return func() {}
	}
	var modelName, roleWire string
	switch {
	case t.council.lead != nil:
		modelName = t.council.lead.Model
		roleWire = memberCaptain
	case len(t.council.members) > 0:
		modelName = t.council.members[0].Model
		roleWire = t.council.members[0].wire
	default:
		return func() {}
	}
	if modelName == "" {
		return func() {}
	}

	titleCtx, titleCancel := context.WithTimeout(t.ctx, titleCallTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := model.Request{
			Role:       roleWire,
			Call:       model.CallPhase,
			Model:      modelName,
			Effort:     "low",
			System:     titleSystemPrompt,
			Messages:   []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
			MaxTokens:  titleMaxTokens,
			NoThinking: true,
		}
		msg, err := t.callOptional(titleCtx, req)
		if err != nil || msg == nil || msg.StopReason != anthropic.StopReasonEndTurn {
			return
		}
		if title := cleanLeadTitle(messageText(msg)); title != "" {
			t.poster.Emit(hub.EventTitle, map[string]any{"title": title})
		}
	}()

	return func() {
		if t.ctx.Err() != nil {
			titleCancel()
			<-done
			return
		}
		grace := min(titleWaitGrace, t.until(t.D))
		if grace > 0 {
			timer := time.NewTimer(grace)
			select {
			case <-done:
				timer.Stop()
				titleCancel()
				return
			case <-timer.C:
			case <-t.ctx.Done():
				timer.Stop()
			}
		}
		titleCancel()
		<-done
	}
}
