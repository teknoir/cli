package council

// The role's model alias decides what runs: the Captain's and Critic's API calls and the Coder's
// OpenCode model, from the snapshot the platform sends. The current fixtures have the Captain and
// the Coder on Opus; standard_snapshot_creator_sonnet.json is the creator snapshot as it was when
// both were on Sonnet, which an older platform still sends and a daemon must still run.

import (
	"testing"

	"github.com/teknoir/cli/pkg/council/model"
)

// The all-Sonnet snapshot validates and runs: the platform's older form is not refused.
func TestSonnetSnapshotValidates(t *testing.T) {
	s := stdSnapshot(t, "creator_sonnet")
	if s.Lead == nil || s.Lead.Model != "sonnet" {
		t.Fatalf("the older snapshot's Captain is %+v", s.Lead)
	}
	for _, m := range s.Members {
		if m.Slug == memberCoder && m.Model != "sonnet" {
			t.Fatalf("the older snapshot's Coder is on %q", m.Model)
		}
	}
	work := newWork(kindAsk, "", "why is r2 degraded?")
	work.Council = s
	c, err := councilFor(t, work, "creator")
	if err != nil {
		t.Fatalf("a snapshot with the Captain and the Coder on sonnet is refused: %v", err)
	}
	if got := modelID(c.lead); got != model.ModelSonnet {
		t.Errorf("the Captain runs on %s, want %s", got, model.ModelSonnet)
	}
}

// End to end with the fakes: an ask turn at read where the Captain convenes the Coder. With the
// current snapshot the Captain's calls name Opus and the Coder task teknoir/claude-opus-5-6; with
// the older all-Sonnet one, Sonnet and teknoir/claude-sonnet-5-6.
func TestCoderTaskModelFollowsTheRole(t *testing.T) {
	for _, tc := range []struct {
		fixture  string
		captain  string
		coderTsk string
	}{
		{"creator", model.ModelOpus, "teknoir/claude-opus-5-6"},
		{"creator_sonnet", model.ModelSonnet, "teknoir/claude-sonnet-5-6"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			h := scenarioAutoCoderAfterPlatformData(t)
			h.useSnapshot(t, tc.fixture)
			h.start(t)
			p := h.waitFinish(t)
			h.stop(t)
			if left := h.model.leftover(); len(left) > 0 {
				t.Fatalf("the fake model was not asked for every scripted answer: %v left over", left)
			}
			if res := p.result(); res.State != stateDone {
				t.Fatalf("finish %q %q %q", res.State, res.ErrCode, res.ErrMsg)
			}
			route := h.model.requests(roleRoute)
			if len(route) == 0 {
				t.Fatal("the Captain made no call")
			}
			for _, r := range route {
				if r.Model != tc.captain {
					t.Errorf("a Captain call asked for %s, want %s", r.Model, tc.captain)
				}
			}
			tasks := h.coder.started()
			if len(tasks) != 1 {
				t.Fatalf("%d coder tasks, want 1", len(tasks))
			}
			if tasks[0].Model != tc.coderTsk {
				t.Errorf("the coder task's model is %q, want %q", tasks[0].Model, tc.coderTsk)
			}
		})
	}
}
