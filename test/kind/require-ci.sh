#!/usr/bin/env bash
# The e2e reboots kind nodes. kind nodes are privileged containers that see the host's
# /dev/watchdog*, and systemd in a rebooting node arms that hardware watchdog and exits without
# disarming it: a host with a hardware watchdog resets itself minutes later. Run it in CI only.

if [[ "${CI:-}" == "true" ]]; then
    exit 0
fi

if [[ "${KURED_E2E_ALLOW_LOCAL:-}" == "reboots-a-disposable-host" ]]; then
    echo "WARNING: running the e2e outside CI (KURED_E2E_ALLOW_LOCAL is set)" >&2
    exit 0
fi

echo "Refusing to run: the e2e reboots kind nodes, which can reset this host through its hardware watchdog." >&2
echo "Run it in CI, or on a disposable VM with KURED_E2E_ALLOW_LOCAL=reboots-a-disposable-host." >&2
exit 1
