---
adr: 0001
title: Silences follow the reboot, not a fixed timer, and cover only what the reboot affects
# draft | proposed | approved | rejected | superseded
status: approved
date: 2026-12-10
supersedes: none
superseded_by: none
---

# ADR-0001: Silences follow the reboot, and cover only what the reboot affects

## Context

kured-alert-silencer watches the kured lock annotation on the kured DaemonSet and, for every node
holding the lock, creates one Alertmanager silence per configured matcher, ending at
`lock.created + --silence-duration` (`pkg/kured/kured.go`, `pkg/silence/silence.go`). The end time
is fixed when the lock is first seen and never moves:

- **Too short:** with a 10m duration, a measured reboot cycle on a storage node took drain 4m50s,
  reboot and boot 13m51s, storage recovery 4m27s (23 min from lock to healthy). The silences
  expired while the node was still booting, and the reboot alerts fired.
- **Too long:** raising the duration to cover the slowest node keeps every silence for that worst
  case on every lock, including a lock whose drain fails and never reboots.
- **Too wide:** each configured matcher becomes its own silence, so matchers are never combined.
  `alertname=X` silences X **cluster-wide**: the same alert from another node, caused by a real
  failure, stays hidden for the whole silence. "Alert X, but only for the node being rebooted"
  cannot be expressed.
- **Existence check too loose:** `silenceExistsUntil` treats _any_ silence with the same matcher
  as "already silenced", including one made by a person or for another node; and it filters on
  `name=value` only, so it never finds a regex matcher, which is re-created on every DaemonSet
  event.

What kured does (kured 1.16.1, `cmd/kured/main.go`, read from source):

- **Reboot path:** acquire the lock (its metadata records whether the node was already
  `unschedulable`), cordon, drain, reboot. After boot the kured pod on that node still holds the
  lock: it uncordons (unless the node was cordoned before the lock), waits `--lock-release-delay`
  (default 0; for example 30m), then releases the lock.
- **Failed drain** (no `--force-reboot`): kured releases the lock at once, uncordons, and retries
  on the next period. The node never rebooted.
- **kured pod restarted while holding the lock:** its startup path uncordons and releases after the
  release delay, without a reboot.
- **Lock TTL** (`--lock-ttl`, default 0): an expired lock can stay in the annotation until another
  node overwrites it.

## Shape

```
                     kured DaemonSet (lock annotation)        Node objects
                                │ watch + tick (30s)              │ get (new, read-only)
                                ▼                                 ▼
                   ┌─────────────────────────────────────────────────────────────┐
                   │ kured-alert-silencer: decide(lock, node, own silences, now) │
                   │   per (node, lock): CREATE | EXTEND to t | EXPIRE | NOTHING │
                   └─────────────────────────────────────────────────────────────┘
                                │ list own silences, active and expired
                                │ post (create, or extend with the same ID) / delete (expire)
                                ▼
                         Alertmanager silences
                         comment record: node, lockCreated, bootID, recoveredAt, done
```

Lifecycle of the silences for one lock:

```
 lock seen          node rebooted           Ready (and uncordoned)      + recovery grace
    │                    │                        │                           │
    ▼                    ▼                        ▼                           ▼
 ──●── DRAINING ────────●── REBOOTING ───────────●── RECOVERING ─────────────●── DONE
       extend lease         extend lease             extend lease              expire, mark done,
                                                                               never re-create
   lock gone, not recovered (failed drain, released early, never came back) ──► DONE
   uncordoned again without a reboot (kured restarted mid-drain) ─────────────► DONE
   node object gone ─────────────────────────────────────────────────────────► DONE
   cap reached (lock.created + --silence-duration) ───────────────────────────► DONE
   silencer down: nothing extends, silences run out within one lease ─────────► (expired)
```

## Decisions

| #   | Decision         | Chosen                                                                                                   | Main alternative                           | Why                                                                              |
| --- | ---------------- | -------------------------------------------------------------------------------------------------------- | ------------------------------------------ | -------------------------------------------------------------------------------- |
| D1  | When it ends     | Node rebooted and recovered, plus `--recovery-grace`; earlier on every no-reboot exit                    | While the kured lock is held               | The lock outlives the reboot by the release delay; a failed drain never needs it |
| D2  | Safety bound     | Hard cap `lock.created + --silence-duration` (flag kept, now a maximum, default 2h)                      | No cap                                     | A node that never comes back must page                                           |
| D3  | How it is held   | Lease: `endsAt = min(now + --lease, cap)`, extended when under half a lease is left                      | Create until the cap, delete when done     | If the silencer is gone, silences run out within one lease: fails toward paging  |
| D4  | State            | None in the process: a record in each own silence's comment, read from active and expired silences       | In-memory map, or a ConfigMap              | Survives restarts; expired records stop re-creation after DONE; no write RBAC    |
| D5  | Reboot detection | `bootID` differs from the one recorded at the first pass; fallback below                                 | kured's reboot-in-progress node annotation | `bootID` needs no kured option; the annotation needs `--annotate-nodes`          |
| D6  | Trigger          | DaemonSet watch events plus a reconcile tick (30s)                                                       | Also watch Nodes                           | Node changes do not touch the DaemonSet; a tick is simpler than a second watch   |
| D7  | Permissions      | Add a ClusterRole with `get` on `nodes`                                                                  | No node access                             | Read-only and minimal; without it D1 and D5 are impossible                       |
| D8  | Compatibility    | New behaviour by default; degrades to "extend while locked, up to the cap" if `get nodes` is forbidden   | Opt-in flag                                | Re-checked every pass, so it upgrades itself once the RBAC lands                 |
| D9  | Scope            | Each configured entry is one silence; an entry with a node matcher silences only the rebooting node      | Every matcher cluster-wide (today)         | Silence only what the reboot affects; the deployment picks per alert             |
| D10 | Config format    | `--silence-matchers-json` items: a matcher (today, one silence each) or a list of matchers (one silence) | A new flag                                 | One flag, old configs keep working                                               |

### D1, D5: the decision per lock

For each lock (node, `lock.created`), and each own record of a recent lock, every pass, first match
wins:

1. **Already done:** an own silence (active or expired) for this node and `lockCreated` carries
   `done: true`: do nothing. This keeps the silences from coming back during the release delay,
   and keeps a node that goes NotReady after its recovery paging.
2. **Node object gone:** expire, done.
3. **Cap reached** (`now ≥ lock.created + --silence-duration`): expire, done.
4. **Recovered:** _rebooted_ and `Ready=True` and (`unschedulable=false`, or the lock metadata
   says the node was already unschedulable before the lock). Record `recoveredAt` once; extend
   until `recoveredAt + --recovery-grace`, then expire, done.
5. **Lock gone** (absent, or past `created + TTL`): expire, done. Covers a failed drain, a lock
   removed by hand, and a rebooted node that is still not Ready when the lock is released.
6. **Uncordoned without a reboot:** not rebooted, seen `unschedulable` on an earlier pass and now
   schedulable again: expire, done (kured restarted mid-drain and gave up).
7. **Otherwise** (draining, rebooting, booting): extend.

**Rebooted** means the node's `status.nodeInfo.bootID` differs from the one recorded at the first
pass that saw this lock. **Fallback** when there is no record (the silencer was down from before the
lock until after the reboot): the `Ready` condition's `lastTransitionTime` is later than
`lock.created + 1m` (clock-skew allowance between kured and the freshly booted kubelet), and
`recoveredAt` is that `lastTransitionTime`; if `recoveredAt + grace` is already past, nothing is
created. `untested`: that `bootID` is always set on the node kinds in use, and the fallback's
behaviour on a `Ready` flap without a reboot (it can only shorten the silence).

`--recovery-grace` covers what comes up after the node: storage daemons rejoining, pods
rescheduled, the alert rules' own `for:` windows. Default **15m**: the measured storage recovery
took 4m27s, plus margin for a slower node and for 5-10m `for:` windows; to be tuned on a measured
reboot of the largest node.

### D3, D4: lease and records

- **Record:** every own silence has `createdBy: kured-alert-silencer` and a comment ending in a
  one-line JSON record, `{"node":…,"lockCreated":…,"bootID":…,"recoveredAt":…,"done":…}`. Before
  expiring at DONE the silencer rewrites the comment with `done: true` (Alertmanager allows a
  comment change in place), then expires it. Expired silences stay readable for Alertmanager's
  retention (default 120h).
- **Reconcile per (node, lock):** compare own active silences with the configured entries (D10),
  an entry being identified by its rendered matchers, each normalised to (name, value, isRegex,
  isEqual with a missing value read as true), sorted, duplicates dropped. Alertmanager stores
  matchers in the order posted and always returns `isEqual`, so the normalising is ours; without
  it every pass would see a mismatch and replace the silence. Each entry is reconciled on its
  own: a failed write for one entry does not skip the others. Missing entry: create.
  Present: extend when under half a lease is left. Own silence whose matcher set is no longer
  configured, or whose `lockCreated` is not the current lock: expire. Two own silences for the
  same (node, entry): keep the latest `endsAt`, expire the rest. Own silence with an unreadable
  record: expire (fails toward paging).
- **Extending** re-posts the silence with its ID, the `startsAt` Alertmanager returned (it moves a
  past `startsAt` to its own now, and only updates in place when `startsAt` and the matchers are
  unchanged), and the new `endsAt`. A 404 (Alertmanager restarted without its silence data, or an
  HA replica that has not received it yet): create a new one. Read from the Alertmanager v0.35
  source (the library version this tool builds against; the server version is the deployment's), `untested` live; the e2e asserts that the ID stays the same across extensions.
- **`--lease`** default **10m**: long enough for the silencer's own pod to be rescheduled and
  pulled when its node is the one being drained. With a 30s tick and extension at half a lease, a
  silence is written about every 5 min.
- **HA Alertmanager:** an extend that lands on a replica that has not yet seen the expiry can bring
  a silence back; the next pass expires it again (the records say done). Bounded by one tick.
- **Silences from 0.0.11** (`createdBy` set, no record) are left alone and run out at their fixed
  end, which is never later than the old duration.
- Silences made by people or other tools are never read as "already silenced" and never touched.

### D9, D10: what a silence covers

**Config (D10).** Each item of `--silence-matchers-json` is one silence:

```json
[
  { "name": "node", "value": "{{.NodeName}}", "isRegex": false },
  [
    { "name": "alertname", "value": "OSDDown", "isRegex": false },
    { "name": "node", "value": "{{.NodeName}}", "isRegex": false }
  ],
  { "name": "alertname", "value": "ClusterHealthWarning", "isRegex": false }
]
```

- A matcher object (today's format) is a silence on that one matcher.
- A list of matchers is one silence on all of them (Alertmanager ANDs the matchers of a silence).
  With a `{{.NodeName}}` matcher it silences that alert only for the node being rebooted; the
  same alert from any other node still pages.
- **Validated at startup**, the process refuses to start otherwise: each item is an object or a
  non-empty list of objects (no `null`, scalars, nested lists or `[]`); every matcher has name,
  value and isRegex, as today; a list where every matcher matches the empty string is rejected
  (Alertmanager rejects such a silence too); two items that normalise to the same matcher set
  (for example `{node=X}` and `[{node=X}]`) are rejected, since they would fight over one
  identity. Templates render with `missingkey=error`: today a misspelt `{{.Nodename}}` renders as
  `<no value>` and the silence silently matches nothing.

**Which alert gets which shape is the deployment's call (D9)**, and depends on what the reboot
does to the alert. A live audit of one environment's reboot alerts (22 `alertname` matchers,
checked against the rules and the alerts that fired during a storage-node reboot) found four kinds:

| Kind                                                                                            | Example                                        | Shape                             |
| ----------------------------------------------------------------------------------------------- | ---------------------------------------------- | --------------------------------- |
| About the node, or about something pinned to it (node-local storage daemons, DaemonSet pods)    | an OSD down, a log agent pod down on that node | node-scoped                       |
| Raised by **observers**: peers, operators or exporters on other nodes report the missing member | Kafka under-replicated partitions, replica lag | cluster-wide, for the reboot only |
| About a workload that is **rescheduled**: its pod's node changes during the reboot              | a stateful pod restarted elsewhere             | cluster-wide, for the reboot only |
| Aggregates and cluster health                                                                   | cluster health colour, quorum at risk, % down  | cluster-wide, for the reboot only |

Findings that shape this:

- **A node matcher needs a node label on the alert.** None of the 22 audited alerts carried one.
  An equality matcher `node="x"` reads a missing label as empty, so a node-scoped entry for an
  unlabelled alert matches nothing and the alert pages on every reboot (a negative matcher,
  `node!="x"`, does match it). The rule must gain the label first, then the entry changes.
- **Some rules must be rewritten, not just labelled.** An alert built on an aggregate (a health
  check, a count of unavailable pods) has no per-node series to label. It must be rewritten over
  the per-member metric before it can be node-scoped; the aggregate itself stays cluster-wide.
- **The join source must survive the node going down.** Checked live during a reboot: the
  pod-to-node metric keeps the rows of DaemonSet pods while their node is NotReady, but a pod
  pinned to the node by a nodeSelector (not a DaemonSet) is evicted by the drain and loses its row.
  For pinned daemons, join on the daemon's own metadata (which names its host) instead. That this
  metadata stays present while the daemon is down is `untested`.
- **Observer alerts carry the wrong node.** In the audited reboot, the brokers on the drained node
  were moved; the under-replication alerts came from the brokers on three _other_ nodes, and
  resolved during the drain, before the node went down. Scoping them to the drained node would
  silence nothing.
- **`pod` and `instance` often name the exporter, not the workload** (an operator or a metrics
  exporter pod), so a join on them points at the exporter's node.

So a reboot keeps two classes of silence: node-scoped, for alerts about the node itself, and
cluster-wide, for alerts the reboot causes elsewhere. Both follow D1, so the cluster-wide ones last
for the reboot plus the grace, not a fixed worst case.

**Narrower option for observer alerts (deployment option, outside the tool).** The tool can only
silence by labels. A deployment can narrow an observer alert in the rule itself, to the groups
that have a member on a cordoned node, for example
`… unless on(namespace) (kube_pod_info * on(node) group_left() (kube_node_spec_unschedulable == 1))`,
or with an Alertmanager inhibition (`equal: [namespace]`) from an equivalent source alert. Then a
cluster with no member on the node still pages. Caveats: the metrics source may itself be on the
drained node; a manual cordon suppresses too; an evicted pod loses its node (above).

## Consequences

- **Silences end minutes after recovery:** on the measured reboot, cluster-wide `alertname`
  silences cover about 38 min (23 min plus the 15m grace) instead of a fixed worst case; a failed
  drain ends them as soon as kured releases the lock.
- **Alerts during the lock-release delay are live again**, by design (D1 rule 1).
- **Node-scoped silences depend on the alert rules** carrying a node label: changing an entry to
  node-scoped before its rule has the label makes that alert page on every reboot. Rule change
  first, entry change second, checked on one reboot **while the node is down**, not at rest. A
  label join must not drop the alert when the join metric is missing (`expr * on(…)
group_left(node) meta or (expr unless on(…) meta)` keeps it, unlabelled). Adding a label
  changes the alert's identity: firing instances resolve and fire again, and `for:` restarts.
- **One foreign silence with several matcher sets** makes Alertmanager v0.35's silence list
  return an error, which blinds the silencer: its silences run out (fails toward paging). Logged
  as an error.
- **New read access to Node objects** (`get`, cluster-scoped). Deployments add it to get the new
  behaviour; without it the tool degrades (D8) and logs a warning every pass.
- **Behaviour change in a public tool:** `--silence-duration` becomes a maximum and its default
  rises from 10m to 2h; new flags `--recovery-grace` (15m) and `--lease` (10m);
  `--silence-matchers-json` also accepts lists of matchers (old configs unchanged). Released as
  **0.1.0** with a CHANGELOG entry.
- **Deployment:** `replicas: 1` and `strategy: Recreate`, so a rollout never runs two silencers;
  the dedup rule handles any overlap anyway.
- **Tests:** the decision is a pure function (lock, node, records, now → create / extend to t /
  expire / nothing) with a table-driven unit test per rule of D1, plus config parsing of both item
  shapes (D10), including the restart fallback,
  the release-delay re-creation case, a node cordoned before the lock, and a failed drain. The e2e
  (CI only) cannot prove reboot detection: kind nodes share the host kernel, so `bootID` is very
  likely the same on every node and unchanged by a kured "reboot" (`untested`; the e2e logs every
  node's `bootID` before and after). It asserts instead: the silences exist during the reboot, the
  silence ID is stable across extensions, which D1 rule ended each lock (from a log line), and,
  with a non-zero `lockReleaseDelay` and `--recovery-grace=1m`, that no active silence is left and
  none comes back before the lock is released.

## Open questions

1. ~~Timings~~ Decided: `--recovery-grace` 15m, `--lease` 10m, `--silence-duration` 2h.
2. ~~New behaviour on by default (D8), released as 0.1.0~~ Decided: yes, a breaking change is
   acceptable, documented in the CHANGELOG.
3. ~~Node-scoped silences (D9)~~ Decided: yes, silences should affect only the node being
   rebooted wherever the alert allows it (D9, D10).

## Review

- **Self-review (2026-12-10):** kured's lock and drain-failure paths checked in the 1.16.1 source;
  the alert label inventory taken from a live Prometheus during a reboot.
- **Independent review (2026-12-10):** two blockers and seven fixes, all folded in.
  - Blocker: after DONE the lock is still held for the release delay, and with state only in active
    silences the next pass re-created them. Fixed with the `done` record, read from expired
    silences too (D1 rule 1, D4).
  - Blocker: `bootID` does not change in kind, so the e2e would pass through the "lock gone" rule
    for the wrong reason. The unit tests now carry D5; the e2e asserts which rule fired.
  - Rule gaps closed: node cordoned before the lock, rebooted but not Ready at release, node
    object gone, kured restarted mid-drain (D1 rules 2, 4, 5, 6).
  - Context corrected: the end time was deterministic, so restarts did not duplicate; the real
    defects are the loose existence check and regex matchers.
  - Extension sends back Alertmanager's `startsAt` and handles 404; dedup and `Recreate` for
    overlapping pods; stale, unconfigured and unreadable records expire; 0.0.11 silences are left
    alone.
  - `get` only on nodes; default cap raised to 2h; lease 10m with extension at half a lease;
    create-until-cap named as the alternative to D3.
  - Nits: release delay default 0, lock TTL, clock skew, HA replay, environment-specific alert
    names generalised.
- **Independent review of the node-scope update (D9, D10), 2026-12-10:** no blockers. Folded in:
  matcher normalisation for the identity (Alertmanager keeps posted order and fills `isEqual`);
  startup validation of both item shapes and `missingkey=error`; per-entry reconcile; aggregate
  rules need a rewrite, not only a label; the join source must survive eviction; a join must not
  drop the alert; "survivors" renamed observers; a narrower rule-side option for observer alerts;
  the Alertmanager version cited is the one built against. It also corrected which node the
  audited observer alerts belonged to; the conclusion held.

## Decision record

- 2026-12-10: drafted, reviewed, proposed.
- 2026-12-10: on by default as a breaking 0.1.0 release, documented in the CHANGELOG (open
  question 2).
- 2026-12-10: updated in place (not a new ADR) to add node-scoped silences (D9, D10), because they
  change the same silence identity as D4. Driven by the user: silences should affect only the node
  being rebooted. Backed by a live audit of the reboot alerts.
- 2026-12-10: approved with `--recovery-grace` 15m, `--lease` 10m, `--silence-duration` 2h
  (open question 1).
