# SimpleK8s Controller

Cluster-side node management.
Runs as a privileged DaemonSet and handles two jobs:

- **Distro updates**: verified staging of signed releases on each
  node's boot partition, with optional window-gated automatic reboots.
- **Node reboots**: concurrency-limited, availability-aware and
  PDB-aware, driven by a small HTTP API.

Back to the [README](../README.md). Design doc: [PLAN.md](../PLAN.md).
For the on-the-node tool, see [nodectl](nodectl.md).

## How to install

Prerequisites: SimpleK8s-distro nodes, cluster-admin `kubectl`, `helm`.

```sh
# 0. Once: the namespace (skip the create if it exists). The labels
#    are what the privileged DaemonSet needs from PodSecurity
#    admission.
kubectl create namespace simplek8s
kubectl label namespace simplek8s \
  pod-security.kubernetes.io/enforce=privileged \
  pod-security.kubernetes.io/audit=restricted \
  pod-security.kubernetes.io/warn=restricted --overwrite

# 1. Install (stages updates by default, never auto-reboots).
helm -n simplek8s install simplek8s-controller \
  oci://ghcr.io/simplek8s/charts/simplek8s-controller --create-namespace

# 2. Verify every node has a Running pod:
kubectl -n simplek8s get pods -o wide
kubectl -n simplek8s logs -l app=simplek8s-controller --tail=3
```

Then give it work (Helm owns the ConfigMap — hand edits are
overwritten on the next `upgrade`): staging runs by default (updates
checked every 12h, no automatic reboots). For automatic reboots, open
a reboots window:

```sh
helm -n simplek8s upgrade simplek8s-controller oci://ghcr.io/simplek8s/charts/simplek8s-controller --reuse-values \
  --set 'config.reboots.windows=["@daily"]'
```

and only then consider unattended reboots (see "Distro updates"
below — canary first, always).

## Observing

```sh
# boot intent (all nodes)
kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.simplek8s\.org/next-kernel}{"\n"}{end}'

# reboot state and pending one-shot schedules (all nodes)
kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.simplek8s\.org/reboot-state}{"\n"}{end}'
kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.simplek8s\.org/reboot-request}{"\n"}{end}'
kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.simplek8s\.org/reboot-at}{"\t"}{.metadata.annotations.simplek8s\.org/reboot-at-force}{"\n"}{end}'

# controller events, all in the "default" namespace (Node is a
# cluster-scoped subject): reboots (RebootDraining, RebootIssued,
# RebootCommandIssued, RebootCompleted, RebootFailed, PDBBlocked,
# DrainSkippedNodeBound, QueuePaused, QueueHeldNotReady, QueueHeldWindow,
# CorruptRebootState, CorruptRebootExec, NodeDisappeared, UncordonBlocked,
# NoValidLeader, RebootAtHeld, RebootAtInvalid) and updates
# (UpdateAvailable, UpdateStaged, UpdateStagingSkipped, UpdateCheckError,
# UpdateApplied, UpdateMismatch, UpdateGoalCorrected, UpdateHeldWindow).
kubectl -n default get events --sort-by=.metadata.creationTimestamp
kubectl -n default get events --field-selector "involvedObject.name=node-1"

# controller logs
kubectl -n simplek8s logs -l app=simplek8s-controller --tail=50
```

> **UTC note**: all timestamps the feature uses — release versions
> (`<ts>`), annotation `since` values, `update-last-check` claims — are
> **UTC** (RFC3339 `Z`). The distro's release tooling stamps UTC; do not
> compare against local time.

## How it works

One binary, two roles per pod:

- **Executor** (every pod, own node only): when its node enters
  `rebooting`, it records `reboot-exec` (issuedAt, host boot ID, attempt,
  pod UID) in one annotation patch and then runs
  `nsenter -t 1 -m -u -i -n -p -- reboot`. After the reboot it comes
  back, compares the host boot ID with the recorded one, and stamps
  `reboot-exec.confirmedAt` if it changed.
- **Orchestrator** (leader only, elected via the
  `simplek8s-controller-leader` coordination.k8s.io Lease in the
  controller's namespace): runs the lifecycle — admission from `requested`
  to `draining`, drain (cordon + eviction, PDB-aware), the
  `draining`→`rebooting` transition, completion detection, and uncordon.

All lifecycle state lives in **four Node annotations** (prefix
`simplek8s.org/`), so a dead controller, a leader change, or even a node
rejoining with a fresh kubelet never loses state:

| Annotation | Content |
| --- | --- |
| `simplek8s.org/reboot-state` | `{"state":"requested\|draining\|rebooting\|completed\|failed","since":"<RFC3339>"}` |
| `simplek8s.org/reboot-request` | `{"id":"<req-id>","by":"<requestedBy>","force":false}` |
| `simplek8s.org/reboot-exec` | `{"issuedAt":"...","bootId":"...","attempt":1,"executorPodUID":"...","confirmedAt":null}` |
| `simplek8s.org/reboot-status` | `{"blockedBy":["<pdb>..."],"error":"...","cordonedPrev":true}` |

`cordonedPrev` records whether the node was already cordoned before the
controller touched it; the controller only uncordons nodes it cordoned.

Separate from this lifecycle state, the one-shot
`simplek8s.org/reboot-at` and `simplek8s.org/reboot-at-force` annotations
schedule a reboot (see *With kubectl (`reboot-at`)* below); the controller
consumes and removes them on admission.

### Lifecycle

```mermaid
stateDiagram-v2
    direction LR
    [*] --> requested: POST /api/v1/reboots
    requested --> draining: admit (one per cycle)
    draining --> rebooting: drain done
    draining --> failed: drain failure / timeout
    rebooting --> completed: Ready + boot-ID evidence
    rebooting --> failed: no effect after grace
    completed --> requested: POST again
    failed --> requested: POST again

    note right of draining
        DELETE clears any state
        except draining (409)
    end note
```

Queue gates while `requested`: at most `reboots.max-concurrent` nodes
in flight, at most 1 control plane, PDB-blocked nodes wait (unless
`force`), a requested node that is NotReady holds the queue. DELETE is
**not** available on `draining` (409: an in-flight drain is not
interruptible — wait out `reboots.drain-timeout`).

Completion evidence: the leader transitions `rebooting`→`completed` only
when the node is Ready **and** either the local pod confirmed the boot ID
change (`confirmedAt`) or the leader itself observed the node NotReady
after `issuedAt` (covers the executor pod dying before confirming).

**Node-bound pods.** A managed pod that shows up on the cordoned node
*after* the drain started is node-bound: its owner is
recreating it there because the pod template pins `spec.nodeName`, which
bypasses both the scheduler and the cordon. Evicting it again would only
churn pods until `reboots.drain-timeout`. The controller treats it like a
DaemonSet pod — skips it, emits a `DrainSkippedNodeBound` warning, and
lets the reboot terminate it; its owner recreates it after the node comes
back. Unmanaged pods keep their existing block-until-force semantics.

## Deployment

```sh
make image            # docker build (VERSION/COMMIT/BUILT baked in)
make deploy           # helm upgrade --install (uses your kubeconfig)
```

`chart/` is a Helm chart: ServiceAccount, RBAC, ConfigMap,
DaemonSet — no Service by design (reach the API via
`kubectl port-forward`, see below), and no Namespace either (it often
holds other things and uninstalling must never delete it; the chart
never manages it). Pin the image per release in PROD:

```sh
helm -n simplek8s install simplek8s-controller ./chart --create-namespace \
  --set image.tag=vX.Y.Z
```

**The API token Secret is optional**: without it the pods still start
and the API serves loopback clients only (i.e. `kubectl port-forward`);
with it, every endpoint but the probes additionally requires its
bearer. Helm-managed (`--set secret.create=true`, stable across
upgrades), or by hand:

```sh
kubectl -n simplek8s create secret generic simplek8s-controller-api-token \
  --from-literal=token="$(openssl rand -hex 32)"
```

Rotation: update the Secret and `kubectl rollout restart -n simplek8s
daemonset/simplek8s-controller` (the token is read once at startup).

Uninstall keeps the namespace (the chart never manages it):

```sh
helm -n simplek8s uninstall simplek8s-controller
```

Canary on one node (what the old `prod-canary` overlay did):

```sh
helm -n simplek8s install simplek8s-controller ./chart --create-namespace \
  --set image.tag=vX.Y.Z \
  --set nodeSelector."kubernetes\.io/hostname"=node-1
```

### Configuration (ConfigMap)

Feature configuration lives in the flat-key ConfigMap
`simplek8s-controller` (namespace `simplek8s`), re-read at the start of
every engine cycle. All values are strings; absent keys fall back to
the built-in defaults, an absent ConfigMap runs entirely on defaults,
and an invalid value keeps the previous one (with a warning) — a config
typo never crashes the controller.

| Key | Default | Meaning |
| --- | --- | --- |
| `reboots.max-concurrent` | `1` | in-flight reboot nodes at once (hard limit 1 for control planes) |
| `reboots.on-failure` | `pause` | `pause`: queue halts while any node is `failed` (clear with DELETE). `continue`: the queue keeps admitting despite `failed` nodes |
| `reboots.drain-timeout` | `10m` | wall-clock cap on the drain phase |
| `reboots.issue-grace` | `15m` | window to re-issue the reboot command after a crash between the annotation patch and `nsenter`; if the boot ID is still unchanged after it, the node goes to `failed` |
| `updates.url` | `https://dl.simplek8s.org/simplek8s/stable` | release repo (root of `SHA256SUMS` + `SHA256SUMS.gpg`). Overridable per node with the `simplek8s.org/update-url` annotation |
| `updates.preserve` | `3` | how many released versions are immune to purge on the boot partition after a successful update (the running version is never purged; purge only runs under space pressure) |
| `updates.max-percent-usage` | `75` | after an update, purge oldest versions until the boot partition usage is at or below this percentage |
| `reboots.windows` | `[]` | cron-style maintenance windows gating **every** non-forced reboot (HTTP API, `reboot-at` annotation, update-driven); `reboot-at-force` is exempt. Empty = OFF (non-forced admission is rejected with 422 / `RebootAtHeld`). Example: `'["@daily"]'` |
| `reboots.window-grace` | `5m` | how long a reboot window stays open after each schedule occurrence |
| `updates.windows` | `'["@every 12h"]'` | windows gating the update *work* (checks, downloads, staging). Explicit `[]` turns updates fully off; absent means the 12h default. One check per window occurrence |
| `updates.window-grace` | `5m` | how long an update window stays open after each schedule occurrence |

Deployment wiring is not feature configuration and stays as a flag:
`--listen` (default `:8080`, API bind address).

## Distro updates

The update feature stages new SimpleK8s releases on each node's boot
partition and, while a `reboots.windows` window is open, reboots the
node into them through the M1 queue — everything gated by maintenance
windows (`updates.windows` for the check/stage work, `reboots.windows`
for the automatic reboots):

- **Default**: check + GPG/sha256-verified staging of the newest
  release + `next-kernel := V`, every 12h. No automatic reboot — the
  operator reboots via the M1 API when ready, or opens a
  `reboots.windows` window: while open, each node's local pod enqueues
  it into the M1 reboot queue (serialization, PDB and CP rules
  unchanged). There is no plan object: pending state is derived from
  `next-kernel` vs `running` + the M1 state, and verification is per
  node (`UpdateApplied` / `UpdateMismatch`, no auto-retry).
- **Fully off**: `updates.windows: '[]'` — no release checks,
  downloads or staging. A per-node `next-kernel` already set is still
  honored at boot, and the bootloader reconciliation still re-points
  it.
- **Pending goal (staged, not rebooted)**: the updater keeps the
  bootloader `DEFAULT` (GRUB `set default` on new images, syslinux
  `DEFAULT` on legacy ones) tracking `next-kernel`; when a newer release
  is published, the goal it installed itself is **superseded** at the
  next window (stage → re-point → move both keys), so a node reboots
  into the newest release instead of one release behind. See *Pinning*.
- **Pinned goal**: an operator edit of `next-kernel` freezes the node —
  no staging, no anchor, no re-point — until it is released.

Windows are cron-style schedule lists (Vixie syntax, see PLAN.md §3.3)
plus a grace period, evaluated against the UTC clock; only the *start*
of work is gated, in-flight work always runs to completion. Defaults:
`reboots.windows` empty (reboots opt-in — non-forced admission via
`reboots.windows` empty (reboots opt-in — non-forced admission via
`POST` or `reboot-at` without a window is rejected/held; `reboot-at-force`
is exempt), `updates.windows` one check per 12h. An explicit
`updates.windows: '[]'` turns the update work fully off; `force`
bypasses the reboot window like it bypasses PDB.

### Release source

The global repo is `updates.url` (root of `SHA256SUMS` +
`SHA256SUMS.gpg`, GPG-verified). A node can override it with the
`simplek8s.org/update-url` annotation. Every release file is verified
against the signed index (sha256) before it is staged — an untrusted repo
can never write to the boot partition.

The updater resolves and stages `simplek8s.<ts>.<flavor>.img.zst` only.
It extracts the kernel plus the managed boot payload from the image
(x86-64 `intel-ucode.img`/`amd-ucode.img` when present and
`EFI/BOOT/MOK.cer`; rpi4/rpi5 firmware, DTB and overlays). Installed
x86 bootloader binaries/configs (shim/GRUB/MBR/`grub-core`), legacy
syslinux files and operator configs (`grub.cfg`, `config.txt`,
`cmdline.txt`, `simplek8s.yaml`) are not overwritten by the payload
sync.

### The update annotations

| Annotation | Meaning |
| --- | --- |
| `simplek8s.org/next-kernel` | Per-node **boot intent**: the release version the node should boot. Written by the updater (staging, supersede, safe-state correction) and by the operator (pin/rollback — see *Pinning*). Deleted only when no local kernel remains (safe-state case). |
| `simplek8s.org/controller-next-kernel` | **Computed by the controller, never edit it.** The value the controller itself last installed as `next-kernel`. Equal → the goal is managed (movable by staging); different → the goal is an operator pin. A pod that predates the annotation leaves it absent, which reads as *unknown* (not a pin) and is stamped by the next controller write. |
| `simplek8s.org/update-url` | Per-node release repo override (takes precedence over `updates.url`). |
| `simplek8s.org/update-last-check` | Newest checked window occurrence (RFC3339 UTC), written by the local pod before each check — at most one check per occurrence, crash-safe. Read-only for operators. |

(The M2 `simplek8s.org/reboot-eligible` marker is abolished: eligibility
is derived, and any leftover is deleted by the pod at startup. Do not
set any of these by hand but `next-kernel`/`update-url`.)

### Pinning: holding a node on a version

Any hand edit of `next-kernel` makes it a **pin**: because
`controller-next-kernel` still names the goal the controller installed,
the two differ and the updater stops touching the node — no staging, no
`DEFAULT` re-point, and the quiescent anchor frozen as well. The
deferral is visible once per (release, goal, reason) as

```
INFO update: newest release deferred latest=<V> goal=<pinned> reason=pinned
```

Pins are how you hold a node on an older or custom kernel, and they
survive reboots (a reboot into the pinned version keeps the pin). To
**release** a pin, either:

```sh
# let the controller re-anchor the goal from scratch:
kubectl annotate node <node> simplek8s.org/next-kernel-
# …or restore the controller's value (both keys agree → managed again):
kubectl annotate node <node> --overwrite simplek8s.org/next-kernel=<controller-next-kernel value>
```

The next open `updates.windows` then stages the newest release and the
node follows the normal reboot flow. Deleting `controller-next-kernel`
is *not* a release path: an absent marker reads as unknown (not a pin)
and is re-stamped by the next controller write.

### Deferring and abandoning auto-reboots

`DELETE /api/v1/reboots/<node>` cancels the **currently queued attempt**
but does not suppress the automatic intent while the node stays eligible
(non-quiescent with staging done): the node is re-enqueued at the next open
`reboots.windows` (defer, not abandon). To abandon the intent, make the
node quiescent — reboot it into the staged version manually, or re-pin
`next-kernel` to `running` (that is a pin too: the node then stays
frozen until you release it, see *Pinning*). A `failed` node is an
operator alarm and is never auto-enqueued; a `completed` node whose
kernel did not take is never auto-retried (`UpdateMismatch` tells you).

### Rollback

Set `next-kernel` back to the currently running version and reboot; the
old kernel is always kept (the purge never deletes the running version):

```sh
kubectl annotate node <node> --overwrite simplek8s.org/next-kernel=<running-V>
```

That edit is a **pin** (see *Pinning*): the node stays on that version
— across reboots — until you release it by deleting `next-kernel` or
setting it equal to `controller-next-kernel`. That is usually what you
want from a rollback; release it when you are ready to follow the
newest release again.

### Unbootable kernel recovery

A kernel that is correctly signed and staged can still fail to boot on
a given node (distro QA owns bootability; the controller cannot
distinguish this case in advance). There is no automatic fallback:
the GRUB menu stays on screen (legacy syslinux images drop to a
`boot:` prompt instead) and the node sits `rebooting` + `NotReady`
(past `reboots.issue-grace`, that shape is the
signal — a healthy reboot flaps Ready for ~1–2 min). Recover via the
machine console:

1. Select a good entry (`SimpleK8s <ts> <arch>`, any kernel file
   present on the boot partition) + Enter — on legacy syslinux
   images, type the good entry name at the `boot:` prompt instead.
   This was proven live (W13, on syslinux).
2. The node lands `completed`+`UpdateMismatch` (goal ≠ running) — no
   auto-retry fires.
3. Repair the bad file (delete it and let the next occurrence re-stage
   it from the verified index, or copy a good one over it), re-pin
   `next-kernel` to `running`, DELETE the state → quiescent.

Prevention without new code: keep `reboots.windows` closed and reboot
nodes one by one through the M1 API (canary), opening the window only
after the release has proven bootable on your hardware.

### Empty boot partition bootstrap

A boot partition with no `simplek8s/` dir (freshly formatted, wiped)
fails verification by design (M5 D2): the pod logs `no verifying boot
partition found` / `board flavor unresolvable` and never writes there
— the controller will not heal this alone. The node must already be
running (reach it by IP over ssh, as root); the procedure below only
restores *updates*, not bootability — a node that cannot boot must be
reimaged instead. One time per node, no pod restart needed (failure is
never cached; detection adopts the files on the next cycle — proven
live, PLAN.md §7.5 F5):

```sh
# 1. Mount the boot partition (PARTLABEL first; MBR layouts like the
#    rpi nodes have no PARTLABEL — use the fs label instead).
mkdir -p /mnt/boot && mount /dev/disk/by-partlabel/boot /mnt/boot \
  || mount -L EFI /mnt/boot  # or: mount -L boot /mnt/boot
# 2. Stage ONE kernel of the node's own flavor by hand
#    (x86-64 | rpi4 [bcm2711] | rpi5 [bcm2712] | arm64 legacy;
#    when in doubt: cat /proc/device-tree/model).
mkdir -p /mnt/boot/simplek8s
curl -o /mnt/boot/simplek8s/simplek8s.<ts>.<flavor>.efi \
  <updates.url>/simplek8s.<ts>.<flavor>.efi
# 3. The partition must also carry its bootloader config
#    (grub/grub.cfg, syslinux/syslinux.cfg, or config.txt) — a fresh
#    distro partition does. If it is missing, stop: that is not a
#    SimpleK8s boot partition.
umount /mnt/boot
```

From there the pod resolves the flavor, stages newer releases on the
next `updates.windows` occurrence, and re-points the bootloader itself
— no manual bootloader edit needed.

### Keyring override

The image embeds the distro public key at
`/etc/simplek8s/pubring.gpg`. To verify a **custom** release repo signed by
a **custom** key, create a Secret (mounted read-only at
`/etc/simplek8s/custom/pubring.gpg`; when the file exists it wins over the
embedded one):

```sh
kubectl -n simplek8s create secret generic simplek8s-controller-keyring \
  --from-file=pubring.gpg=/path/to/custom-pubring.gpg
```

Then set `updates.url` (or the per-node `update-url` annotation) to the
custom repo. Absent Secret → the embedded keyring is used.

## Scheduling reboots

### With the HTTP API

Plain HTTP on the pod port. No Service exists by design and there is
no TLS: reach it with `kubectl port-forward` (your own credentials,
RBAC and audit apply), never exposed; with the token Secret present,
every mutating/reading endpoint (except `/livez`, `/readyz`) requires
`Authorization: Bearer <token>` — without it, only loopback clients
(the port-forward path itself) are served and direct cluster traffic
gets 403.

```sh
kubectl port-forward -n simplek8s daemonset/simplek8s-controller 1880:8080 &
# schedule reboots for specific nodes (or all nodes with "*")
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"nodes":["node-1","node-2"],"requestedBy":"user","force":false}' \
  http://127.0.0.1:1880/api/v1/reboots

# what is in flight / pending
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:1880/api/v1/reboots

# one node
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:1880/api/v1/reboots/node-1

# clear a node's reboot state (see semantics below)
curl -X DELETE -H "Authorization: Bearer $TOKEN" http://127.0.0.1:1880/api/v1/reboots/node-1
```

`POST` always answers **202** with a partial result
(`{"accepted":[...],"rejected":[{"node","code","reason"}]}`); per-node
rejections: `404` unknown node, `422` node not Ready or controller pod
not Running on it, `409` state not re-requestable (currently
`requested`/`draining`/`rebooting`, or a corrupt state), `503` API
server unreachable.

`DELETE` semantics (per fresh state): `requested` → clear (any cordon is
the operator's, left alone); `draining` → **409, not interruptible**
(wait it out or wait for the drain timeout); `rebooting`/`completed`/
`failed` → clear the four annotations and uncordon **only if the
controller was the one that cordoned** (`cordonedPrev` known absent);
corrupt state → guaranteed uniform clear, no uncordon. Success is
`204`.

### With kubectl (`reboot-at`)

Set the `simplek8s.org/reboot-at` annotation on the Nodes you want to
reboot. The value is an RFC3339 timestamp in UTC, or the literal `now`
for immediate admission. The leader checks due annotations every cycle
and, once due, runs the same admission checks as `POST /api/v1/reboots`
(then removes both schedule annotations in the same conditional patch
that writes the four lifecycle annotations). `at` is a **no-earlier-than**
time, not an exact time: non-forced reboots still obey `reboots.windows`,
PDBs and the queue limits (`reboots.max-concurrent`, one control plane at
a time).

`simplek8s.org/reboot-at-force` has the same value grammar and schedule
mechanics but takes the forced admission path (`force: true`, `by:
"reboot-at-force"`): it skips `reboots.windows` and PDBs, while node
existence/Ready, the controller pod on the node, re-requestable state,
the queue/CP gate and `reboots.max-concurrent` still apply.

Both annotations may coexist: whichever is admitted first triggers the
reboot and the same patch removes **both**. A future `reboot-at-force`
does not block an earlier due `reboot-at` admitted in an open window; if
both are due in the same cycle, `reboot-at-force` wins. Anyone able to
annotate Nodes can force a reboot bypassing windows and PDBs — treat
`reboot-at-force` as a privileged action. If admission is not possible
yet, the annotation stays and a rate-limited `RebootAtHeld` Event
explains why; an invalid value emits a `RebootAtInvalid` warning and is
ignored until fixed or removed (one controller log line per distinct
signature transition, like the Event). Delete the annotation before
admission to cancel. A Node joining after either annotation was applied
does not inherit the schedule.
```sh
# All nodes, immediately (admitted on the next leader cycle)
kubectl annotate nodes --all --overwrite simplek8s.org/reboot-at=now

# All nodes, at a specific UTC time instead of now
kubectl annotate nodes --all --overwrite \
  simplek8s.org/reboot-at=2026-12-27T03:00:00Z

# Only workers (every node without the control-plane role)
kubectl annotate nodes -l '!node-role.kubernetes.io/control-plane' \
  --overwrite simplek8s.org/reboot-at=now

# Only nodes carrying a specific label
kubectl annotate nodes -l 'pool=gpu' --overwrite \
  simplek8s.org/reboot-at=now

# Only nodes that have not booted their staged next-kernel yet
# (requires jq; compares next-kernel with the running kernel version)
kubectl get nodes -o json | jq -r '
  .items[]
  | select(.metadata.annotations["simplek8s.org/next-kernel"] != null)
  | select(.status.nodeInfo.kernelVersion | test("simplek8s-[0-9]+"))
  | select((.status.nodeInfo.kernelVersion
             | capture("simplek8s-(?<v>[0-9]+)").v)
           != .metadata.annotations["simplek8s.org/next-kernel"])
  | .metadata.name' \
  | xargs -r -I{} kubectl annotate node {} --overwrite \
      simplek8s.org/reboot-at=now

# Force immediately, bypassing windows and PDBs (privileged)
kubectl annotate nodes --all --overwrite simplek8s.org/reboot-at-force=now

# Cancel pending schedules before admission
kubectl annotate nodes --all simplek8s.org/reboot-at- simplek8s.org/reboot-at-force-
```

## Failure handling, pause/resume, hand repair

- **Queue paused**: with `reboots.on-failure: pause`, any node in
  `failed` halts the queue (`QueuePaused` event). Resume by clearing the
  node: `DELETE /api/v1/reboots/<node>`.
- **Drain stuck**: evictions can wait for `terminationGracePeriodSeconds`
  and PDBs. Escape hatches: wait out `reboots.drain-timeout` (node goes
  to `failed` either way — `pause` halts the queue, `continue` lets other nodes proceed), or clear all
  four annotations by hand **and** `kubectl uncordon <node>`:

  ```sh
  kubectl annotate node <node> \
    simplek8s.org/reboot-state- simplek8s.org/reboot-request- \
    simplek8s.org/reboot-exec- simplek8s.org/reboot-status-
  kubectl uncordon <node>
  ```

- **Node that never returns** (bricked distro, hardware): it stays
  `rebooting`, holding its concurrency slot — the queue does not advance
  on its own, and no assumption is made about the node's fate.
  Visibility: `NotReady` + annotations + Events. Escape:
  `DELETE /api/v1/reboots/<node>`.
- **Corrupt state** (hand-edited annotation no longer parses): the node
  holds a concurrency slot and emits `CorruptRebootState` with both
  escapes. Repair the JSON in place, or clear via `DELETE` (guaranteed
  uniform clear, no uncordon).
- **Hand-repair caveat**: do **not** delete `simplek8s.org/reboot-status`
  whole when the node is cordoned — it holds `cordonedPrev`. Losing it
  flips the uncordon rule from "operator cordoned, leave it" to
  "controller cordoned, uncordon it" (or, for DELETE, from preserve to
  uncordon). Repair individual fields instead, e.g. clear only the error:

  ```sh
  kubectl annotate node <node> --overwrite \
    simplek8s.org/reboot-status='{"error":""}'
  ```

  (adjust to keep any `cordonedPrev`/`blockedBy` you need).
- **Uncordon blocked**: `UncordonBlocked` event means `reboot-status` is
  unreadable; the cordon is preserved until you repair the annotation or
  `kubectl uncordon` manually.

## Safety notes

- **Scheduling a reboot wipes the node's local ephemeral storage**
  (emptyDir, tmpfs, container writable layers). Unlike `kubectl drain`
  there is deliberately **no local-storage gate**: the reboot destroys
  that storage anyway, so the drain neither blocks on it nor evicts it
  differently. Schedule nodes carrying local-storage workloads with
  care; PDB-protected pods will block the drain regardless (unless
  `force`).
- **Control planes**: at most 1 CP node reboots at any time, and CP
  nodes always sort after workers in the queue. Rebooting a CP node of a
  single-CP cluster takes the API server down until the node returns;
  the controller's state is annotation-derived, so it resumes cleanly
  afterwards, but expect the cluster to be unavailable during the gap.
- **API transport**: plain HTTP with a bearer token, reachable only
  via `kubectl port-forward` (no Service, no TLS); do not expose the pod
  port publicly without TLS termination.
- **Privilege**: the DaemonSet pod is privileged (it must reach PID 1's
  namespaces to issue `reboot`). Treat the `simplek8s` namespace and its
  token Secret accordingly.

## Development

```sh
make            # vet + test + build
make test       # test-go + gocyclo -over 15 + misspell
make image      # docker image with version/commit/built baked in
make deploy     # helm upgrade --install ./chart (TAG=vX.Y.Z pins the image)
```

CI (`.github/workflows/`) runs `gofmt` check + `vet` + `test` + `build`
on every push and PR, plus `helm lint` and chart renders — docs-only
changes skip it all. Pushing a branch also publishes a multi-arch
(`amd64`/`arm64`) image to GHCR after tests pass (branch name as tag).
Pushing a `vX.Y.Z` tag (always a full run) publishes the versioned
image (`X.Y.Z`, `X.Y`, `latest`), pushes the chart
(`oci://ghcr.io/simplek8s/charts/simplek8s-controller`, same version)
and creates the GitHub Release with static binaries.

Layout:

```text
cmd/simplek8s-controller/   entrypoint (flags, env, wiring)
cmd/nodectl/                local-node admin CLI (see nodectl.md)
internal/admission/          shared per-node admission checks (API + reboot-at)
internal/cron/               maintenance-window schedule parser + openness
internal/config/            flat-key ConfigMap config (defaults, last-valid-wins)
internal/kube/              stdlib REST client + minimal K8s types
internal/nodestate/         node annotations: schema, parse, patches
internal/engine/            poll loop, leader election (Lease), roles
internal/features/reboot/   orchestrator, executor, drain, PDB
internal/features/update/   release check (verified index), staging, bootloader writers
internal/updatecore/        code shared with nodectl (no kube imports)
internal/api/               HTTP API (token auth, reboots endpoints)
internal/kubetest/          fake API server for tests (stdlib only)
internal/planrefs/           guard test: comment PLAN.md refs must resolve
chart/                      Helm chart (ServiceAccount, RBAC, ConfigMap,
                            DaemonSet, optional Secret)
```
