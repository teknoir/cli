package council

// The kit text per reader (stage 3b cross-review findings X7 and X8): who runs a device command is
// decided by the bot's own level and the reader's run level, never by the platform alone. The words
// "not enabled on this platform" belong to a platform whose device access is off; "Act as me" is the
// answer only when the bot itself is at read.

import (
	"strings"
	"testing"

	"github.com/teknoir/cli/pkg/agentkit"
	"github.com/teknoir/cli/pkg/council/hub"
	"github.com/teknoir/cli/pkg/council/tools"
)

// The sentences of the teknoir-platform guide, one per reader.
const (
	guideHasDevice  = "You have a device shell at Act as me with device access"
	guideLeadDevice = "Device commands are not yours at this level"
	guideBotRead    = "At Read only a device command is the person's"
	guideNoDevice   = "Device access is not enabled on this platform yet"
)

// platformGuide is the whole teknoir-platform guide as the role reads it this turn: one page of the
// book is not enough to see every sentence.
func platformGuide(t *testing.T, c *turnCouncil, r *runRole) string {
	t.Helper()
	return guideText(t, "teknoir-platform", c.kitView(r))
}

// guideText is the whole body of a guide of the embedded kit, rendered for v.
func guideText(t *testing.T, name string, v agentkit.View) string {
	t.Helper()
	b := testBook()
	s, ok := b.skills[name]
	if !ok {
		t.Fatalf("the book has no guide %s", name)
	}
	out, err := b.body(name, s.text, v)
	if err != nil {
		t.Fatalf("render %s: %v", name, err)
	}
	return string(out)
}

// memberAt is the Standard council run at botLevel with every member's ceiling narrowed to level; the
// lead keeps its tools.
func memberAt(t *testing.T, botLevel, level string, deviceAccess bool, leadTools []string) *turnCouncil {
	t.Helper()
	s := customSnapshot(t, func(s *hub.Snapshot) {
		s.DeviceAccess = deviceAccess
		s.Lead.Tools = append(append([]string{}, s.Lead.Tools...), leadTools...)
		for i := range s.Members {
			s.Members[i].Level = level
		}
	})
	return customCouncilWith(t, s, botLevel)
}

// X7: a creator role without run_tnctl on a device-enabled platform runs below the bot: it is told
// the lead or another member runs the command, never that the platform lacks device access.
func TestKitTextCreatorBelowTheBotsLevel(t *testing.T) {
	c := memberAt(t, tools.LevelCreator, tools.LevelCreator, true, []string{toolRunTnctl})
	fleet := roleOfSlug(t, c, "fleet")
	if fleet.runLevel != tools.LevelCreator {
		t.Fatalf("fleet runs at %q, want creator", fleet.runLevel)
	}
	text := platformGuide(t, c, fleet)
	if !strings.Contains(text, guideLeadDevice) {
		t.Errorf("a creator member without run_tnctl lacks the lead-runs-it sentence:\n%s", text)
	}
	for _, bad := range []string{guideNoDevice, guideBotRead, "say Act as me with device access lets you run it"} {
		if strings.Contains(text, bad) {
			t.Errorf("a creator member without run_tnctl was told %q:\n%s", bad, text)
		}
	}
	// The lead, offered run_tnctl, runs them itself.
	if lead := platformGuide(t, c, c.lead); !strings.Contains(lead, guideHasDevice) {
		t.Errorf("the lead with run_tnctl lacks the device shell sentence:\n%s", lead)
	}
}

// X8: a read-ceiling member on an Act-as-me bot is told its own level is the limit, not to ask for
// Act as me (the bot already has it).
func TestKitTextReadCeilingOnAnActAsMeBot(t *testing.T) {
	c := memberAt(t, tools.LevelCreator, "read", true, []string{toolRunTnctl})
	fleet := roleOfSlug(t, c, "fleet")
	if fleet.runLevel != "read" {
		t.Fatalf("fleet runs at %q, want read", fleet.runLevel)
	}
	text := platformGuide(t, c, fleet)
	if !strings.Contains(text, guideLeadDevice) {
		t.Errorf("a read member on an Act-as-me bot lacks the lead-runs-it sentence:\n%s", text)
	}
	for _, bad := range []string{guideBotRead, guideNoDevice, "say Act as me with"} {
		if strings.Contains(text, bad) {
			t.Errorf("a read member on an Act-as-me bot was told %q:\n%s", bad, text)
		}
	}
	// The device paragraph of its member prompt agrees: the limit is the level, not the platform.
	if line := roleDeviceLine(c, roleOfSlug(t, c, "fleet")); line != "" {
		t.Errorf("a read member got a device paragraph: %q", line)
	}
	lead := platformGuide(t, c, c.lead)
	if !strings.Contains(lead, guideHasDevice) {
		t.Errorf("the lead on the same bot lacks the device shell sentence:\n%s", lead)
	}
}

// The bot itself at read: Act as me is the way to hands. With device access off on the platform that
// is no answer, so the reader is told the platform has none.
func TestKitTextBotAtRead(t *testing.T) {
	c := memberAt(t, "read", tools.LevelCreator, true, []string{toolRunTnctl})
	text := platformGuide(t, c, c.lead)
	if !strings.Contains(text, guideBotRead) {
		t.Errorf("a bot at read lacks the Act as me sentence:\n%s", text)
	}
	if strings.Contains(text, guideLeadDevice) || strings.Contains(text, guideNoDevice) {
		t.Errorf("a bot at read on a device-enabled platform was told the wrong reason:\n%s", text)
	}
	if line := leadDeviceLine(c); !strings.Contains(line, "Act as me lets this bot run it") {
		t.Errorf("a bot at read: device paragraph %q", line)
	}

	// Device access off on the platform: the bot at read is told so, not to ask for Act as me.
	off := memberAt(t, "read", tools.LevelCreator, false, []string{toolRunTnctl})
	text = platformGuide(t, off, off.lead)
	if !strings.Contains(text, guideNoDevice) || strings.Contains(text, guideBotRead) {
		t.Errorf("a bot at read on a platform without device access:\n%s", text)
	}
}

// A platform with device access off: every reader that would run a command is told so.
func TestKitTextDeviceAccessOff(t *testing.T) {
	c := memberAt(t, tools.LevelCreator, tools.LevelCreator, false, []string{toolRunTnctl})
	for _, r := range []*runRole{c.lead, roleOfSlug(t, c, "fleet")} {
		text := platformGuide(t, c, r)
		if !strings.Contains(text, guideNoDevice) {
			t.Errorf("%s on a platform without device access lacks the sentence:\n%s", r.Slug, text)
		}
		if strings.Contains(text, guideLeadDevice) || strings.Contains(text, guideHasDevice) {
			t.Errorf("%s on a platform without device access was told otherwise:\n%s", r.Slug, text)
		}
	}
	if line := leadDeviceLine(c); !strings.Contains(line, "not enabled for this bot on this platform") {
		t.Errorf("the lead's device paragraph %q", line)
	}
}

// The council guide draws the same line: a role below the bot's level reads the lead-runs-it words.
func TestCouncilKitTextPerReader(t *testing.T) {
	c := memberAt(t, tools.LevelCreator, tools.LevelCreator, true, []string{toolRunTnctl})
	fleet := roleOfSlug(t, c, "fleet")
	text, _, err := testBook().read("teknoir-council", 0, c.kitView(fleet))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Device commands are not yours to run at this level or with your tools") {
		t.Errorf("a creator member below the bot's level lacks the council sentence:\n%s", text)
	}
	if strings.Contains(text, "Device access is not enabled on this platform yet") || strings.Contains(text, "Act as me with device access lets the bot run it") {
		t.Errorf("a creator member below the bot's level was told the wrong reason:\n%s", text)
	}
}
