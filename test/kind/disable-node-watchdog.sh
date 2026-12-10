#!/usr/bin/env bash
# kind nodes are privileged containers that see the host's /dev/watchdog*. When kured reboots a
# node, its systemd arms the hardware watchdog for the reboot (RebootWatchdogSec, 10 min by
# default) and the container exits without disarming it, so the host resets. Turn the watchdog
# off in every node's systemd before any reboot, and fail if it is still on.
set -euo pipefail

KUBECTL_CMD="${KUBECTL_CMD:-kubectl}"
CONF=/etc/systemd/system.conf.d/99-no-watchdog.conf

for nodename in $("$KUBECTL_CMD" get nodes -o name); do
    node="${nodename/node\//}"
    docker exec "$node" mkdir -p /etc/systemd/system.conf.d
    printf '[Manager]\nRuntimeWatchdogSec=0\nRebootWatchdogSec=0\nKExecWatchdogSec=0\n' \
        | docker exec -i "$node" tee "$CONF" > /dev/null
    docker exec "$node" systemctl daemon-reexec
    for prop in RuntimeWatchdogUSec RebootWatchdogUSec KExecWatchdogUSec; do
        value=$(docker exec "$node" systemctl show -p "$prop" --value)
        if [[ "$value" != "0" ]]; then
            echo "Failure: $node still has $prop=$value" >&2
            exit 1
        fi
    done
    echo "$node: hardware watchdog disabled in systemd"
done
