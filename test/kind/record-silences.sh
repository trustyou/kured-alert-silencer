#!/usr/bin/env bash
# Records, every few seconds until "$RECORD_DIR/stop" exists: Alertmanager's silences (one JSON
# line per snapshot), kured's lock annotation, and the logs of every kured-alert-silencer pod
# seen (a pod evicted by a drain keeps its last copy). check-silences.sh asserts on the record.
# Run it in the background before the reboots start.

KUBECTL_CMD="${KUBECTL_CMD:-kubectl}"
RECORD_DIR="${RECORD_DIR:-${RUNNER_TEMP:-/tmp}/kured-alert-silencer-e2e}"
INTERVAL="${INTERVAL:-5}"

mkdir -p "$RECORD_DIR"
rm -f "$RECORD_DIR/stop" "$RECORD_DIR/stopped"

lock_annotation='{.metadata.annotations.weave\.works/kured-node-lock}'

until [[ -f "$RECORD_DIR/stop" ]]; do
    now=$(date -u +%Y-%m-%dT%H:%M:%SZ)

    if silences=$("$KUBECTL_CMD" exec -n default alertmanager-0 -- wget -qO- http://localhost:9093/api/v2/silences 2>/dev/null) \
        && [[ -n "$silences" ]]; then
        jq -c --arg ts "$now" '{ts: $ts, silences: .}' <<< "$silences" >> "$RECORD_DIR/silences.jsonl"
    fi

    lock=$("$KUBECTL_CMD" get ds -n kube-system kured -o jsonpath="$lock_annotation" 2>/dev/null)
    echo "$now $lock" >> "$RECORD_DIR/locks.log"

    for pod in $("$KUBECTL_CMD" get pods -n kube-system -l app.kubernetes.io/name=kured-alert-silencer -o name 2>/dev/null); do
        "$KUBECTL_CMD" logs -n kube-system "$pod" > "$RECORD_DIR/logs-${pod#pod/}.tmp" 2>/dev/null \
            && mv "$RECORD_DIR/logs-${pod#pod/}.tmp" "$RECORD_DIR/logs-${pod#pod/}.log"
    done

    sleep "$INTERVAL"
done

touch "$RECORD_DIR/stopped"
