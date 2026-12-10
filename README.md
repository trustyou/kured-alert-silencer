# kured-alert-silencer

`kured-alert-silencer` is a tool designed to automatically silence alerts in Alertmanager during the reboot process of Kubernetes nodes managed by Kured. This ensures that the alerts triggered by node reboots do not create unnecessary noise in your monitoring system. Silences follow the reboot: they start when Kured takes the lock, and end a short grace period after the node is back, or as soon as the reboot is abandoned. Silence matchers are Go templates, so a silence can cover only the node being rebooted.

## Features

- Automatically silences alerts during Kured node reboots
- Silences end when the node is back (rebooted, Ready and uncordoned) plus a grace period, with a maximum duration
- A silence per configured entry: one matcher, or several matchers ANDed, so an alert can be silenced only for the rebooting node
- Templated silence matchers using `{{ .NodeName }}` and Go templates
- Seamless integration with Kubernetes and Alertmanager

## How it works

For each node that holds Kured's lock, the silencer keeps one Alertmanager silence per configured
entry. It re-checks every lock on each change of the Kured DaemonSet and every 30 seconds:

- Silences are written to end one `--lease` ahead and extended in place (same silence ID) while
  the reboot is in progress, so they run out on their own if the silencer stops.
- A silence ends, whichever comes first:
  - `--recovery-grace` after the node has rebooted (new boot ID), is Ready and is uncordoned
    (a node that was cordoned before the reboot only needs to be Ready). The grace runs from
    the node's Ready transition, or from when it was seen uncordoned if Kured uncordoned it
    later, so a silencer that was down does not restart it;
  - when Kured releases the lock, for example after a failed drain;
  - when the node was uncordoned without a reboot, or its Node object is deleted;
  - `--silence-duration` after the lock was taken, at the latest.
- Once a silence has ended for a lock, it is not created again for that lock, even while Kured
  keeps the lock for its `lockReleaseDelay`: alerts in that window page again. The same holds
  when the silences ran out while the silencer was down and the lock is gone by the time it is
  back.
- The silencer keeps no state of its own: each silence's comment carries a small JSON record
  (node, lock, boot ID, recovery time, done), read back from active and expired silences, so a
  restart picks up where it left off. The log line `lock ended` names the rule that ended a lock.
- Silences created by other users, and those of `kured-alert-silencer` 0.0.x, are left alone.
- If the silencer is not allowed to read Node objects, it logs a warning and degrades to keeping
  silences while the lock is held, up to `--silence-duration`. It upgrades itself once the access
  is granted. Any other error reading a node is logged and skips that node for the pass: its
  silences are neither ended nor extended, and run out within a lease if the errors persist.
  Every call to the Kubernetes API and to Alertmanager times out after 10s, so one hung
  connection does not hold up the other locks.

## Installation

### Prerequisites

Before installing `kured-alert-silencer`, ensure that the following components are already installed in your Kubernetes cluster:

- Kured
- Alertmanager

### Installation Steps

1. **Apply RBAC Configuration**:
   Apply the necessary RBAC configuration to grant `kured-alert-silencer` the required permissions.

   ```bash
   kubectl apply -f install/kubernetes/rbac.yaml
   ```

2. **Deploy kured-alert-silencer**:
   Adjust the deployment parameters to match your cluster environment and apply the deployment configuration.

   ```bash
   kubectl apply -f install/kubernetes/deployment.yaml
   ```

## Compatibility

The following table lists the versions of `kured-alert-silencer`, Kured, and Kubernetes that have been tested and verified to work together:

| kured-alert-silencer | Kured  | Kubernetes |
| -------------------- | ------ | ---------- |
| 0.0.11               | 1.15.1 | 1.29, 1.30 |

## Configuration

| Flag                      | Default                                                              | Description                                                                                 |
| ------------------------- | -------------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| `--alertmanager-url`      | `http://localhost:9093`                                              | Alertmanager URL                                                                            |
| `--silence-matchers-json` | `[{"name": "instance", "value": "{{.NodeName}}", "isRegex": false}]` | Silences to keep during a reboot, see below                                                 |
| `--silence-duration`      | `2h`                                                                 | Maximum duration: no silence lasts past the lock creation plus this                         |
| `--recovery-grace`        | `15m`                                                                | How long silences stay once the rebooted node is Ready and uncordoned                       |
| `--lease`                 | `10m`                                                                | How far ahead silences end; they are extended when under half a lease is left. Minimum `2m` |
| `--ds-namespace`          | `kube-system`                                                        | Namespace of the Kured DaemonSet                                                            |
| `--ds-name`               | `kured`                                                              | Name of the Kured DaemonSet                                                                 |
| `--lock-annotation`       | `weave.works/kured-node-lock`                                        | Annotation in which Kured records the lock                                                  |
| `--log-format`            | `text`                                                               | `text` or `json`                                                                            |
| `--log-level`             | `info`                                                               | `debug`, `info`, `warn`, `error`, `fatal` or `panic`                                        |

To view the full usage, run:

```bash
docker run --rm -i ghcr.io/trustyou/kured-alert-silencer:0.0.11 --help
```

### Silence matchers

Each item of `--silence-matchers-json` is one silence:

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

- A matcher object is a silence on that one matcher.
- A list of matchers is one silence on all of them (Alertmanager ANDs the matchers of a silence).
  With a `{{.NodeName}}` matcher it silences that alert only for the node being rebooted; the same
  alert from any other node still pages.
- A matcher has `name`, `value` and `isRegex`, and optionally `isEqual` (default `true`).
  `{{.NodeName}}` is the only template value.

A node-scoped silence needs the alert to carry the node label: an equality matcher reads a missing
label as empty, so it matches nothing and the alert still pages. Add the label to the alert rule
first, then make its silence node-scoped.

The configuration is validated at startup, and the silencer refuses to start if:

- an item is not a matcher object or a non-empty list of matcher objects (`null`, scalars,
  nested lists and `[]` are rejected), or the list itself is empty;
- a matcher lacks `name`, `value` or `isRegex`, has an empty name or an invalid regex;
- every matcher of a silence matches the empty string (Alertmanager rejects such a silence);
- two items are the same silence for every node, whatever the order of their matchers (for
  example `{node=X}` and `[{node=X}]`);
- a template uses an unknown key, such as `{{.Nodename}}`.

Two items that are the same silence for one node only, such as `{node="{{.NodeName}}"}` and
`{node="worker-1"}`, are accepted: for that node the later item is skipped with a warning. A
matcher name that is not a classic label name (`[a-zA-Z_][a-zA-Z0-9_]*`) logs a warning at
startup: Alertmanager accepts it by default, but rejects it in `classic-mode`.

### Permissions

`install/kubernetes/rbac.yaml` grants `get` and `watch` on the Kured DaemonSet, and `get` on
Nodes (cluster-wide) to see a node's boot ID, Ready condition and cordon. Run a single replica
with `strategy: Recreate`, as `install/kubernetes/deployment.yaml` does, so a rollout never runs
two silencers.

### Upgrading from 0.0.x

0.1.0 changes the behaviour:

- `--silence-duration` is now a maximum, and its default rises from `10m` to `2h`. Silences end
  when the node is back plus `--recovery-grace`, or when the lock is released.
- New flags `--recovery-grace` and `--lease`.
- The silencer needs `get` on Nodes: apply the new `rbac.yaml`. Without it, it degrades to keeping
  silences while the lock is held, up to `--silence-duration`.
- `--silence-matchers-json` also accepts lists of matchers; existing configurations keep working,
  but are now validated at startup.
- Silences created by 0.0.x are left to run out on their own.

## Future Enhancements

- Implement authentication for Alertmanager

## Contributing

Contributions are welcome! Please open an issue or submit a pull request on GitHub. For major changes, please open an issue first to discuss what you would like to change.
