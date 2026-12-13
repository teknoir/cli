package council

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/model"
)

const (
	// titleMaxPromptRunes caps how much of the person's first prompt is fed to the title call.
	titleMaxPromptRunes = 2000
	// titleMaxRunes matches the hub's 60-character limit for lead-written conversation titles.
	titleMaxRunes = 60
	// titleMaxTokens keeps the parallel title call tiny and cheap.
	titleMaxTokens int64 = 24
	// titleWaitGrace is the maximum time a very fast turn waits for an in-flight title before cancelling it.
	titleWaitGrace = 2 * time.Second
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

// cleanLeadTitle turns raw model output into one clean, single-line title of at most 60 runes,
// or "" if nothing usable remains.
func cleanLeadTitle(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var line string
	for _, candidate := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(candidate)
		if trimmed != "" {
			line = trimmed
			break
		}
	}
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
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	// Strip matching surrounding quotes, backticks, bold markers, or leading heading hashes.
	for {
		prev := cleaned
		if strings.HasPrefix(cleaned, "**") && strings.HasSuffix(cleaned, "**") && len(cleaned) >= 4 {
			cleaned = strings.TrimSpace(cleaned[2 : len(cleaned)-2])
		}
		if len(cleaned) >= 2 {
			first, last := cleaned[0], cleaned[len(cleaned)-1]
			if (first == '"' && last == '"') || (first == '\'' && last == '\'') || (first == '`' && last == '`') {
				cleaned = strings.TrimSpace(cleaned[1 : len(cleaned)-1])
			}
		}
		cleaned = strings.TrimSpace(strings.TrimLeft(cleaned, "#"))
		if cleaned == prev {
			break
		}
	}
	cleaned = strings.TrimSpace(cutRunes(cleaned, titleMaxRunes))
	return cleaned
}

// startTitle launches one tiny parallel title call when the hub requested `wantTitle: true` on an
// interactive turn. Its input is strictly the person's own first prompt (at most 2,000 runes) —
// never history or tool output — so device data cannot steer it. Any error or budget refusal is
// silently ignored. The returned wait function must be deferred before returning from orchestrate
// so the goroutine always exits before usage is finalized and Finish is sent.
func (t *turn) startTitle() func() {
	if !t.work.WantTitle || t.council == nil || t.council.unattended() {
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

	titleCtx, titleCancel := context.WithCancel(t.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := model.Request{
			Role:      roleWire,
			Call:      model.CallPhase,
			Model:     modelName,
			Effort:    "low",
			System:    titleSystemPrompt,
			Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
			MaxTokens: titleMaxTokens,
		}
		msg, _, err := t.callGated(titleCtx, t.budget.beginOptional, req, nil)
		if err != nil || msg == nil {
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
