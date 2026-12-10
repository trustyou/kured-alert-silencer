package silence

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trustyou/kured-alert-silencer/pkg/kured"
)

var (
	lockCreated = time.Date(2026, time.March, 2, 10, 0, 0, 0, time.UTC)
	longAgo     = lockCreated.Add(-30 * 24 * time.Hour)
	timing      = Timing{Cap: 2 * time.Hour, Lease: 10 * time.Minute, Grace: 15 * time.Minute}
)

func at(d time.Duration) time.Time { return lockCreated.Add(d) }

func timePtr(t time.Time) *time.Time { return &t }

func lockHeld() *kured.Lock {
	return &kured.Lock{NodeID: "node1", Created: lockCreated}
}

// nodeUp is a Ready, schedulable node that has been up since long before the lock
func nodeUp(bootID string) kured.NodeState {
	return kured.NodeState{Found: true, BootID: bootID, Ready: true, ReadyTransition: longAgo}
}

func withRecord(mutate func(*Record)) *Record {
	record := &Record{Node: "node1", LockCreated: lockCreated, BootID: "boot-1"}
	mutate(record)
	return record
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name   string
		lock   *kured.Lock
		node   kured.NodeState
		record *Record
		now    time.Time

		wantAction Action
		wantRule   Rule
		wantUntil  time.Time
		// checks on the record the decision writes
		check func(t *testing.T, r Record)
	}{
		// First pass
		{
			name: "first pass: lock held, node not rebooted yet: create for one lease, record the bootID",
			lock: lockHeld(), node: nodeUp("boot-1"), now: at(10 * time.Second),
			wantAction: ActionCreate, wantRule: RuleInProgress, wantUntil: at(10*time.Second + 10*time.Minute),
			check: func(t *testing.T, r Record) {
				assert.Equal(t, "boot-1", r.BootID)
				assert.False(t, r.Done)
				assert.Nil(t, r.RecoveredAt)
			},
		},

		// Rule 1: already done
		{
			name: "rule 1: done, lock still held for the release delay: nothing, never re-created",
			lock: lockHeld(), node: nodeUp("boot-2"),
			record:     withRecord(func(r *Record) { r.Done = true; r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(40 * time.Minute),
			wantAction: ActionNothing, wantRule: RuleAlreadyDone,
		},
		{
			name: "rule 1: done, node NotReady after its recovery: nothing, it pages",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", ReadyTransition: at(45 * time.Minute)},
			record:     withRecord(func(r *Record) { r.Done = true }),
			now:        at(46 * time.Minute),
			wantAction: ActionNothing, wantRule: RuleAlreadyDone,
		},

		// Rule 2: node object gone
		{
			name: "rule 2: node object gone: expire, done",
			lock: lockHeld(), node: kured.NodeState{Found: false}, record: withRecord(func(*Record) {}),
			now:        at(5 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleNodeGone,
			check: func(t *testing.T, r Record) { assert.True(t, r.Done) },
		},

		// Rule 3: cap
		{
			name: "rule 3: cap reached while the node never came back: expire, done",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-1", ReadyTransition: at(5 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(2 * time.Hour),
			wantAction: ActionExpire, wantRule: RuleCapReached,
			check: func(t *testing.T, r Record) { assert.True(t, r.Done) },
		},
		{
			name: "rule 3: a lease never reaches past the cap",
			lock: lockHeld(), node: nodeUp("boot-1"), record: withRecord(func(*Record) {}),
			now:        at(115 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress, wantUntil: at(2 * time.Hour),
		},

		// Rule 4: recovered
		{
			name: "rule 4: rebooted, Ready, uncordoned: recoveredAt is the Ready transition, extend",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(20 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(30 * time.Minute),
			check: func(t *testing.T, r Record) {
				require.NotNil(t, r.RecoveredAt)
				assert.Equal(t, at(18*time.Minute), *r.RecoveredAt)
				assert.Equal(t, "boot-1", r.BootID, "the pre-reboot bootID stays recorded")
			},
		},
		{
			name: "rule 4: recoveredAt is recorded once",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(30 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(35 * time.Minute),
			check: func(t *testing.T, r Record) { assert.Equal(t, at(20*time.Minute), *r.RecoveredAt) },
		},
		{
			name: "rule 4: recovery grace over: expire, done, while the lock is still held",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(35 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleRecovered,
			check: func(t *testing.T, r Record) { assert.True(t, r.Done) },
		},
		{
			name:       "rule 4: node cordoned before the lock stays cordoned: still recovered",
			lock:       &kured.Lock{NodeID: "node1", Created: lockCreated, UnschedulableBefore: true},
			node:       kured.NodeState{Found: true, BootID: "boot-2", Ready: true, Unschedulable: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(20 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered,
			check: func(t *testing.T, r Record) {
				assert.True(t, r.CordonedBeforeLock)
				assert.NotNil(t, r.RecoveredAt)
			},
		},
		{
			name:       "rule 4: cordoned before the lock, lock released: the record keeps it recovered",
			lock:       nil,
			node:       kured.NodeState{Found: true, BootID: "boot-2", Ready: true, Unschedulable: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.CordonedBeforeLock = true; r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(25 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered,
		},
		{
			name: "rule 4: lock released right after the reboot (no release delay): grace still applies",
			lock: nil, node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(19 * time.Minute)) }),
			now:        at(25 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(34 * time.Minute),
		},
		{
			name: "rebooted and Ready but kured has not uncordoned yet: in progress, remember it",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, Unschedulable: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(19 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress,
			check: func(t *testing.T, r Record) {
				assert.Nil(t, r.RecoveredAt)
				assert.True(t, r.CordonedAfterReboot)
			},
		},
		{
			name: "rule 4: kured uncordoned later than the node became Ready: recovered at the first pass that sees it",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true; r.CordonedAfterReboot = true }),
			now:        at(25 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(35 * time.Minute),
			check: func(t *testing.T, r Record) { assert.Equal(t, at(25*time.Minute), *r.RecoveredAt) },
		},
		{
			name: "rule 4: silencer was down, the node recovered longer than the grace ago: expire, no new grace",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(50 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleRecovered,
			check: func(t *testing.T, r Record) { assert.Equal(t, at(19*time.Minute), *r.RecoveredAt) },
		},
		{
			name: "rule 4: Ready did not change during the lock (reboot faster than NotReady): recovered now",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: longAgo},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(30 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(40 * time.Minute),
			check: func(t *testing.T, r Record) { assert.Equal(t, at(30*time.Minute), *r.RecoveredAt) },
		},
		{
			name: "rule 4: Ready transition ahead of the silencer's clock: recovered now",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(31 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(30 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered,
			check: func(t *testing.T, r Record) { assert.Equal(t, at(30*time.Minute), *r.RecoveredAt) },
		},
		{
			name: "rule 4: NotReady again within the grace: the grace still runs from recoveredAt",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", ReadyTransition: at(25 * time.Minute)},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(30 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(35 * time.Minute),
		},

		// Rule 5: lock gone
		{
			name: "rule 5: failed drain, kured released the lock: expire, done",
			lock: nil, node: nodeUp("boot-1"),
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(6 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleLockGone,
		},
		{
			name:       "rule 5: lock past its TTL: expire, done",
			lock:       &kured.Lock{NodeID: "node1", Created: lockCreated, TTL: 30 * time.Minute},
			node:       kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, Ready: true, ReadyTransition: longAgo},
			record:     withRecord(func(*Record) {}),
			now:        at(30 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleLockGone,
		},
		{
			name: "rule 5: rebooted but still not Ready when the lock is released: expire, done",
			lock: nil, node: kured.NodeState{Found: true, BootID: "boot-2", ReadyTransition: at(10 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(25 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleLockGone,
		},

		// Rule 6: uncordoned without a reboot
		{
			name: "rule 6: kured restarted mid-drain and uncordoned without a reboot: expire, done",
			lock: lockHeld(), node: nodeUp("boot-1"),
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(4 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleUncordoned,
		},
		{
			name: "rule 6 needs an earlier pass that saw the node cordoned",
			lock: lockHeld(), node: nodeUp("boot-1"),
			record:     withRecord(func(*Record) {}),
			now:        at(1 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress,
		},

		// Rule 7: in progress
		{
			name: "rule 7: draining: extend, remember the cordon",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, Ready: true, ReadyTransition: longAgo},
			record:     withRecord(func(*Record) {}),
			now:        at(2 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress, wantUntil: at(12 * time.Minute),
			check: func(t *testing.T, r Record) { assert.True(t, r.SeenCordoned) },
		},
		{
			name: "rule 7: rebooting, NotReady with the old bootID: extend",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(6 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(8 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress,
		},
		{
			name: "rule 7: booted with a new bootID, not Ready yet: extend",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Unschedulable: true, ReadyTransition: at(6 * time.Minute)},
			record:     withRecord(func(r *Record) { r.SeenCordoned = true }),
			now:        at(12 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleInProgress,
		},

		// D5 fallback: no record, the silencer did not see the node before its reboot
		{
			name: "fallback: silencer restarted after the reboot, Ready after the lock: recovered at the Ready transition",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(10 * time.Minute)},
			now:        at(15 * time.Minute),
			wantAction: ActionCreate, wantRule: RuleRecovered, wantUntil: at(25 * time.Minute),
			check: func(t *testing.T, r Record) {
				require.NotNil(t, r.RecoveredAt)
				assert.Equal(t, at(10*time.Minute), *r.RecoveredAt)
				assert.Equal(t, "", r.BootID, "the pre-reboot bootID is unknown")
			},
		},
		{
			name: "fallback: recovered and grace already over: nothing is created",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(10 * time.Minute)},
			now:        at(30 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleRecovered,
		},
		{
			name: "fallback: Ready transition within the clock skew allowance is not a reboot",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-1", Ready: true, ReadyTransition: at(30 * time.Second)},
			now:        at(2 * time.Minute),
			wantAction: ActionCreate, wantRule: RuleInProgress,
			check: func(t *testing.T, r Record) { assert.Equal(t, "boot-1", r.BootID) },
		},
		{
			name: "fallback: NotReady since after the lock: rebooting, bootID stays unknown",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Unschedulable: true, ReadyTransition: at(5 * time.Minute)},
			now:        at(6 * time.Minute),
			wantAction: ActionCreate, wantRule: RuleInProgress,
			check: func(t *testing.T, r Record) { assert.Equal(t, "", r.BootID) },
		},
		{
			name: "fallback: later pass with an unknown bootID keeps the recorded recoveredAt",
			lock: lockHeld(), node: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(10 * time.Minute)},
			record:     withRecord(func(r *Record) { r.BootID = ""; r.RecoveredAt = timePtr(at(10 * time.Minute)) }),
			now:        at(20 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(25 * time.Minute),
		},

		// D8: nodes cannot be read
		{
			name: "D8: node unreadable, lock held: extend while locked",
			lock: lockHeld(), node: kured.NodeState{Unknown: true}, record: withRecord(func(r *Record) { r.BootID = "" }),
			now:        at(50 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleNodesUnknown, wantUntil: at(60 * time.Minute),
			check: func(t *testing.T, r Record) { assert.Equal(t, "", r.BootID, "no bootID without the node") },
		},
		{
			name: "D8: node unreadable, lock released: expire, done",
			lock: nil, node: kured.NodeState{Unknown: true}, record: withRecord(func(*Record) {}),
			now:        at(50 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleLockGone,
		},
		{
			name: "D8: node unreadable, cap reached: expire, done",
			lock: lockHeld(), node: kured.NodeState{Unknown: true}, record: withRecord(func(*Record) {}),
			now:        at(2 * time.Hour),
			wantAction: ActionExpire, wantRule: RuleCapReached,
		},
		{
			name: "D8: node unreadable after recovery, lock held: keep until recoveredAt + grace only",
			lock: lockHeld(), node: kured.NodeState{Unknown: true},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(30 * time.Minute),
			wantAction: ActionExtend, wantRule: RuleRecovered, wantUntil: at(35 * time.Minute),
		},
		{
			name: "D8: node unreadable after recovery, grace over, lock held: expire, done",
			lock: lockHeld(), node: kured.NodeState{Unknown: true},
			record:     withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) }),
			now:        at(35 * time.Minute),
			wantAction: ActionExpire, wantRule: RuleRecovered,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision := Decide(Input{
				Node:        "node1",
				LockCreated: lockCreated,
				Lock:        tt.lock,
				NodeState:   tt.node,
				Record:      tt.record,
				Now:         tt.now,
				Timing:      timing,
			})

			assert.Equal(t, tt.wantAction, decision.Action, "action")
			assert.Equal(t, tt.wantRule, decision.Rule, "rule")
			if !tt.wantUntil.IsZero() {
				assert.Equal(t, tt.wantUntil, decision.Until, "until")
			}
			if tt.wantAction == ActionExpire {
				assert.True(t, decision.Record.Done, "an expire marks the record done")
			}
			assert.Equal(t, "node1", decision.Record.Node)
			assert.True(t, lockCreated.Equal(decision.Record.LockCreated))
			if tt.check != nil {
				tt.check(t, decision.Record)
			}
		})
	}
}

func TestDecideDoesNotMutateItsInput(t *testing.T) {
	record := withRecord(func(r *Record) { r.RecoveredAt = timePtr(at(20 * time.Minute)) })
	before := *record
	beforeRecoveredAt := *record.RecoveredAt

	Decide(Input{
		Node: "node1", LockCreated: lockCreated, Lock: lockHeld(),
		NodeState: kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(18 * time.Minute)},
		Record:    record, Now: at(40 * time.Minute), Timing: timing,
	})

	assert.Equal(t, before.Done, record.Done)
	assert.Equal(t, beforeRecoveredAt, *record.RecoveredAt)
}

// A whole reboot, pass by pass, as kured drives it with a lock release delay
func TestDecideRebootSequence(t *testing.T) {
	var record *Record
	pass := func(now time.Time, lock *kured.Lock, node kured.NodeState) Decision {
		d := Decide(Input{Node: "node1", LockCreated: lockCreated, Lock: lock, NodeState: node, Record: record, Now: now, Timing: timing})
		written := d.Record
		record = &written
		return d
	}

	steps := []struct {
		now    time.Duration
		lock   *kured.Lock
		node   kured.NodeState
		action Action
		rule   Rule
	}{
		{0, lockHeld(), nodeUp("boot-1"), ActionCreate, RuleInProgress},
		{1 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-1", Ready: true, Unschedulable: true, ReadyTransition: longAgo}, ActionExtend, RuleInProgress},
		{6 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(6 * time.Minute)}, ActionExtend, RuleInProgress},
		{18 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-2", Unschedulable: true, ReadyTransition: at(6 * time.Minute)}, ActionExtend, RuleInProgress},
		{20 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)}, ActionExtend, RuleRecovered},
		{35 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)}, ActionExpire, RuleRecovered},
		// lock release delay: the lock is still held, nothing comes back
		{40 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)}, ActionNothing, RuleAlreadyDone},
		{45 * time.Minute, lockHeld(), kured.NodeState{Found: true, BootID: "boot-2", ReadyTransition: at(44 * time.Minute)}, ActionNothing, RuleAlreadyDone},
	}

	for _, step := range steps {
		d := pass(at(step.now), step.lock, step.node)
		assert.Equal(t, step.action, d.Action, "at +%s", step.now)
		assert.Equal(t, step.rule, d.Rule, "at +%s", step.now)
	}
}
