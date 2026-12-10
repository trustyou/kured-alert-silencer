package silence

import (
	"time"

	"github.com/trustyou/kured-alert-silencer/pkg/kured"
)

// clockSkewAllowance is the margin between kured's lock timestamp and the Ready transition set by
// the kubelet of a freshly booted node, for the reboot detection fallback
const clockSkewAllowance = time.Minute

// Action is what to do with the silences of one lock
type Action int

const (
	// ActionNothing leaves the silences as they are
	ActionNothing Action = iota
	// ActionCreate creates the silences until Decision.Until (first pass that sees the lock)
	ActionCreate
	// ActionExtend keeps the silences until Decision.Until: missing ones are created, present
	// ones are extended when under half a lease is left
	ActionExtend
	// ActionExpire marks the record done and expires the silences
	ActionExpire
)

func (a Action) String() string {
	switch a {
	case ActionCreate:
		return "create"
	case ActionExtend:
		return "extend"
	case ActionExpire:
		return "expire"
	default:
		return "nothing"
	}
}

// Rule names the D1 rule that made a decision; logged when a lock ends
type Rule string

const (
	RuleAlreadyDone   Rule = "already-done"              // D1 rule 1
	RuleNodeGone      Rule = "node-gone"                 // D1 rule 2
	RuleCapReached    Rule = "cap-reached"               // D1 rule 3
	RuleRecovered     Rule = "recovered"                 // D1 rule 4
	RuleLockGone      Rule = "lock-gone"                 // D1 rule 5
	RuleUncordoned    Rule = "uncordoned-without-reboot" // D1 rule 6
	RuleInProgress    Rule = "in-progress"               // D1 rule 7
	RuleNodesUnknown  Rule = "in-progress-nodes-unknown" // D8: extend while locked
	RuleSupersededBy  Rule = "superseded-by-newer-lock"  // a newer lock of the same node
	RuleRanOut        Rule = "ran-out-after-lock-gone"   // D3: every silence ran out, lock gone
	RuleUnreadable    Rule = "unreadable-record"         // D4: fails toward paging
	RuleNotConfigured Rule = "matchers-not-configured"   // D4: entry removed from the config
)

// Timing holds the durations of the silence lifecycle
type Timing struct {
	// Cap is --silence-duration: silences never last past lockCreated + Cap (D2)
	Cap time.Duration
	// Lease is --lease: silences end within one lease if nothing extends them (D3)
	Lease time.Duration
	// Grace is --recovery-grace: how long silences stay after the node recovered (D1)
	Grace time.Duration
}

// Input is everything the decision for one lock depends on
type Input struct {
	Node        string
	LockCreated time.Time
	// Lock is the lock as found in the kured annotation, nil when it is no longer there
	Lock *kured.Lock
	// NodeState is the Node object, read this pass
	NodeState kured.NodeState
	// Record is the merged record of the lock's own silences, nil when there is none yet
	Record *Record
	Now    time.Time
	Timing Timing
}

// Decision is the outcome for one lock
type Decision struct {
	Action Action
	// Until is the end the silences must reach, for ActionCreate and ActionExtend
	Until time.Time
	// Rule is the D1 rule that decided
	Rule Rule
	// Record is the record to write into the silences
	Record Record
}

// Decide is the decision per lock (ADR-0001, D1 and D5): first matching rule wins.
// It is a pure function of its input.
func Decide(in Input) Decision {
	record := Record{Node: in.Node, LockCreated: in.LockCreated}
	if in.Record != nil {
		record = *in.Record
		if in.Record.RecoveredAt != nil {
			recoveredAt := *in.Record.RecoveredAt
			record.RecoveredAt = &recoveredAt
		}
	}
	if in.Lock != nil && in.Lock.UnschedulableBefore {
		record.CordonedBeforeLock = true
	}

	silenceAction := ActionExtend
	if in.Record == nil {
		silenceAction = ActionCreate
	}
	capAt := in.LockCreated.Add(in.Timing.Cap)
	// keepUntil keeps the silences for one more lease, never past the cap nor past limit
	keepUntil := func(rule Rule, limit time.Time) Decision {
		until := in.Now.Add(in.Timing.Lease)
		if until.After(capAt) {
			until = capAt
		}
		if !limit.IsZero() && until.After(limit) {
			until = limit
		}
		return Decision{Action: silenceAction, Until: until, Rule: rule, Record: record}
	}
	keep := func(rule Rule) Decision {
		return keepUntil(rule, time.Time{})
	}
	end := func(rule Rule) Decision {
		record.Done = true
		return Decision{Action: ActionExpire, Rule: rule, Record: record}
	}
	// recovered is rule 4 once recoveredAt is recorded: keep until recoveredAt + grace, then end
	recovered := func() Decision {
		graceEnd := record.RecoveredAt.Add(in.Timing.Grace)
		if !in.Now.Before(graceEnd) {
			return end(RuleRecovered)
		}
		return keepUntil(RuleRecovered, graceEnd)
	}

	// 1. Already done
	if record.Done {
		return Decision{Action: ActionNothing, Rule: RuleAlreadyDone, Record: record}
	}

	node := in.NodeState
	// 2. Node object gone
	if !node.Found && !node.Unknown {
		return end(RuleNodeGone)
	}

	// 3. Cap reached
	if !in.Now.Before(capAt) {
		return end(RuleCapReached)
	}

	// 4, recorded earlier: recoveredAt is recorded once, the grace runs from it whatever the
	// node does next, and also when the node cannot be read
	if record.RecoveredAt != nil {
		return recovered()
	}

	lockHeld := in.Lock != nil && !in.Lock.Expired(in.Now)

	// D8: the node cannot be read, extend while locked, up to the cap
	if node.Unknown {
		if !lockHeld {
			return end(RuleLockGone)
		}
		return keep(RuleNodesUnknown)
	}

	// D5: rebooted. A bootID recorded before the reboot is compared; without one (the silencer
	// did not see the node before its reboot, or could not read it), the Ready transition
	// after the lock tells instead, and the bootID stays unknown for this lock.
	rebooted := false
	if record.BootID != "" {
		rebooted = node.BootID != "" && node.BootID != record.BootID
	} else {
		rebooted = !node.ReadyTransition.IsZero() &&
			node.ReadyTransition.After(in.LockCreated.Add(clockSkewAllowance))
		if !rebooted {
			record.BootID = node.BootID
		}
	}

	seenCordonedBefore := record.SeenCordoned
	if node.Unschedulable {
		record.SeenCordoned = true
	}

	// 4. Recovered
	if rebooted && node.Ready {
		if !node.Unschedulable || record.CordonedBeforeLock {
			// Recovery started when the node became Ready during this lock, also when the
			// silencer was down and sees it only now. When kured uncordoned it later than that
			// (seen cordoned after the reboot), or Ready did not change during the lock, it
			// started at the latest this pass.
			recoveredAt := in.Now
			if !record.CordonedAfterReboot &&
				node.ReadyTransition.After(in.LockCreated) && node.ReadyTransition.Before(in.Now) {
				recoveredAt = node.ReadyTransition
			}
			record.RecoveredAt = &recoveredAt
			return recovered()
		}
		record.CordonedAfterReboot = true
	}

	// 5. Lock gone
	if !lockHeld {
		return end(RuleLockGone)
	}

	// 6. Uncordoned without a reboot
	if !rebooted && seenCordonedBefore && !node.Unschedulable {
		return end(RuleUncordoned)
	}

	// 7. Otherwise: draining, rebooting, booting
	return keep(RuleInProgress)
}
