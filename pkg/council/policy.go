package council

// needCritique reports whether an ask turn's reviewer reads the members' reports (spec 7.5, D17), and
// why: the Thorough mode, an unattended turn, a tool result any role saw only part of (the lead's own
// included), a member that did not finish, a report whose confidence is low, any Coder report, even one
// whose task never started (it holds the bot key: its changes need not leave a file in its work dir,
// D20), an act call that ran (the turn changed something: acts are the lead's own act calls, the
// members' ride in their evidence), or a member's proposal. A tool result that is an error does not
// count by itself. When none holds, the reviewer is not needed. A report's open questions and
// findings without evidence do not count: a non-data role's findings carry no evidence by design, and
// the reviewer checks both when it runs.
func needCritique(thorough, unattended, truncated bool, reports []memberResult, acts []evidence) (bool, string) {
	switch {
	case thorough:
		return true, "thorough"
	case unattended:
		return true, "unattended"
	case truncated:
		return true, "truncated"
	}
	for _, m := range reports {
		if m.report != nil && m.report.partial {
			return true, "incomplete"
		}
	}
	for _, m := range reports {
		if m.report != nil && m.report.Confidence == confidenceLow {
			return true, "low confidence"
		}
	}
	for _, m := range reports {
		if m.coder != nil {
			return true, "coder"
		}
	}
	for _, e := range acts {
		if changedByAct(e) {
			return true, "changes"
		}
	}
	for _, m := range reports {
		for _, e := range m.evidence {
			if changedByAct(e) {
				return true, "changes"
			}
		}
	}
	for _, m := range reports {
		if m.report != nil && len(m.report.Proposals) > 0 {
			return true, "proposal"
		}
	}
	return false, "not needed"
}

// changedByAct reports whether an act call ran, succeeded and changed something: its command
// exited 0 and it was not a read (a tnctl get or list).
func changedByAct(e evidence) bool { return e.Act && !e.Read && e.Exit != nil && *e.Exit == 0 }
