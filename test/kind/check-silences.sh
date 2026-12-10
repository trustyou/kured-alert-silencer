#!/usr/bin/env bash
# Asserts on what record-silences.sh recorded during the reboots: every rebooted node had a
# silence, each silence kept its ID across extensions (one ID per node, lock and matchers), the
# silencer ended every node's silences by a decision (not only by letting them run out), and once
# the locks are released no silence is left or comes back.

# Last worker is used to run alertmanager and should not be rebooted
NODECOUNT=${NODECOUNT:-4}
KUBECTL_CMD="${KUBECTL_CMD:-kubectl}"
RECORD_DIR="${RECORD_DIR:-${RUNNER_TEMP:-/tmp}/kured-alert-silencer-e2e}"
# kured keeps the last lock for its lockReleaseDelay after the reboot
LOCK_WAIT_SECONDS=${LOCK_WAIT_SECONDS:-600}
# Two reconcile ticks of the silencer plus one recording interval
SETTLE_SECONDS=${SETTLE_SECONDS:-70}

failed=0
function fail {
    echo "Failure: $*"
    failed=1
}

# Prints the number of locks kured holds, or "error" when the DaemonSet cannot be read. kured
# removes the annotation altogether when it releases the last lock with concurrency 1.
function held_locks {
    local annotation
    if ! annotation=$("$KUBECTL_CMD" get ds -n kube-system kured -o jsonpath='{.metadata.annotations.weave\.works/kured-node-lock}'); then
        echo "error"
        return
    fi
    if [[ -z "$annotation" ]]; then
        echo 0
        return
    fi
    jq -r 'if has("locks") then (.locks // [] | length) elif (.nodeID // "") == "" then 0 else 1 end' <<< "$annotation" ||
        echo "error"
}

echo "Waiting up to ${LOCK_WAIT_SECONDS}s for kured to release every lock"
waited=0
until [[ "$(held_locks)" == "0" ]]; do
    if (( waited >= LOCK_WAIT_SECONDS )); then
        fail "kured still holds a lock after ${LOCK_WAIT_SECONDS}s"
        break
    fi
    sleep 10
    (( waited += 10 ))
done
echo "Locks released, letting the silencer settle for ${SETTLE_SECONDS}s"
sleep "$SETTLE_SECONDS"

touch "$RECORD_DIR/stop"
for _ in $(seq 1 30); do
    [[ -f "$RECORD_DIR/stopped" ]] && break
    sleep 2
done
if [[ ! -s "$RECORD_DIR/silences.jsonl" ]]; then
    echo "Failure: no silences were recorded in $RECORD_DIR"
    exit 1
fi
echo "$(wc -l < "$RECORD_DIR/silences.jsonl") snapshots recorded"

# Own silences of each snapshot, with the record from the last line of their comment
# shellcheck disable=SC2016 # jq variables
OWN='
def own: .silences[]
  | select(.createdBy == "kured-alert-silencer")
  | ((.comment // "") | split("\n") | last) as $line
  | select($line | startswith("{"))
  | ($line | fromjson) as $r
  | {id, state: .status.state, endsAt, node: $r.node, lockCreated: $r.lockCreated, done: ($r.done // false),
     recovered: ($r.recoveredAt != null),
     identity: ([.matchers[] | {name, value, isRegex, isEqual: (.isEqual // true)}] | sort | tostring)};
'
# query [jq options...] FILTER
function query {
    local filter="${*: -1}"
    jq -s -r "${@:1:$#-1}" "$OWN $filter" "$RECORD_DIR/silences.jsonl"
}

mapfile -t nodes < <(query '[.[] | own | select(.state == "active") | .node] | unique | .[]')
echo "Nodes that had an active silence: ${nodes[*]}"
if [[ "${#nodes[@]}" != "$NODECOUNT" ]]; then
    fail "${#nodes[@]} nodes had an active silence, expected $NODECOUNT"
fi

replaced=$(query '[.[] | own] | group_by([.node, .lockCreated, .identity])
  | map(select((map(.id) | unique | length) > 1) | "\(.[0].node) \(.[0].lockCreated) \(.[0].identity): \(map(.id) | unique)") | .[]')
if [[ -n "$replaced" ]]; then
    fail "silences were replaced instead of extended in place:"
    echo "$replaced"
fi

# Informational: a short lock can end before its silences are due for an extension (under half
# a lease left), so whether any was extended depends on how long kind takes to reboot. Whatever
# was extended kept its ID, which the check above asserts.
extended=$(query '[.[] | own | select(.state == "active")] | group_by(.id) | map(select((map(.endsAt) | unique | length) > 1)) | length')
echo "$extended silences were extended in place"

left=$(query 'last | [own | select(.state == "active") | "\(.node) \(.id)"] | .[]')
if [[ -n "$left" ]]; then
    fail "active silences left after every lock was released:"
    echo "$left"
fi

# shellcheck disable=SC2016 # jq variables
came_back=$(query '[to_entries[] | .key as $i | .value | own | . + {i: $i}]
  | group_by([.node, .lockCreated])
  | map((map(select(.done and .state == "expired") | .i) | min) as $done
        | select($done != null) | .[] | select(.state == "active" and .i > $done) | "\(.node) \(.id) at snapshot \(.i)")
  | unique | .[]')
if [[ -n "$came_back" ]]; then
    fail "silences came back after their lock was done:"
    echo "$came_back"
fi

# Every node's silences were ended by a decision, read from the silences themselves (expired ones
# stay listed for Alertmanager's retention): a record marked done, or a recorded recovery, which
# bounds the last extension to recoveredAt + --recovery-grace. Silences that only ran out on
# their lease carry neither.
# shellcheck disable=SC2016 # jq variables
not_ended=$(query --argjson nodes "$(jq -nc '$ARGS.positional' --args "${nodes[@]}")" '
  (last | [own | select(.done or .recovered) | .node] | unique) as $ended
  | $nodes - $ended | .[]')
if [[ -n "$not_ended" ]]; then
    fail "silences not ended by a decision (no done record, no recorded recovery) for:"
    echo "$not_ended"
fi

# Which rule of the ADR ended each lock, from the logs (informational: the recorder copies the
# logs every few seconds, so a pod evicted right after a lock ended can lose the line). kind nodes
# share the host kernel, so their boot ID does not change on a reboot.
for node in "${nodes[@]}"; do
    echo "Lock of $node ended:"
    cat "$RECORD_DIR"/logs-*.log 2>/dev/null | grep 'lock ended' | grep -E "node=${node}( |\$)|\"node\":\"${node}\"" \
        || echo "  (no \"lock ended\" line captured)"
done

if (( failed )); then
    echo "Lock annotations recorded:"
    uniq -f 1 "$RECORD_DIR/locks.log"
    for log in "$RECORD_DIR"/logs-*.log; do
        echo "############################################################"
        echo "$log:"
        cat "$log"
    done
    exit 1
fi
echo "Success: every rebooted node was silenced, silences kept their ID and ended with their lock."
