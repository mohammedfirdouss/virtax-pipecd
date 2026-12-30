# Evidence: the plugin running through PipeCD on a real virtax cluster

Run on 30 Dec 2026 (times in stage logs are CET, +01:00; `vx` captures are UTC).

## Setup

- **Cluster**: virtax 0.1.27, single node, on a boxd machine (x86-64, 4 vCPU, 16 GiB, Ubuntu 24.04). API on the machine's private address, plaintext.
- **PipeCD**: control plane v0.57.0 (docker compose: server, ops, envoy gateway, MySQL, MinIO, Redis), on the same machine, gateway bound to 127.0.0.1 only. The UI is reached over an SSH tunnel and needs the project's static admin login.
- **piped**: pipedv1 built from the v0.57.0 tag, with two plugins: this one (`virtax`, built from `feat/plugin`) and PipeCD's `waitapproval`. App config lives in a git repo on the machine (`file://` remote).
- **Reproduce**: `scripts/cluster-setup.sh` (registry, registry credential, PayLane images), then `scripts/pipecd/pipecd-up.sh` (control plane, piped, app repo) and `cpinit addapp` to register the app (pipectl v0.57 cannot set plugin deploy targets). No secrets are in the repo; the scripts generate them on the machine.
- **App**: PayLane (`demo/paylane`), a payment ledger on a 64 MiB data disk at `/var/lib/paylane`. Pipeline: `VIRTAX_REHEARSE → VIRTAX_POINT → VIRTAX_CANARY → VIRTAX_PROMOTE → WAIT_APPROVAL`, auto rollback on. Canary limit 200 MiB, 20 s, checks every 2 s.

Each scenario was one git commit to the app repo (changing `image:`), deployed by piped. Full stage logs, copied from the PipeCD UI: [pipecd-stage-logs.txt](evidence/pipecd-stage-logs.txt). `vx machine list` before, during and after each scenario: [vx-machine-lists.txt](evidence/vx-machine-lists.txt), recorded every 0.5 s on the machine during the run. State at the end: [vx-final-state.txt](evidence/vx-final-state.txt).

## Numbers

| What | Value | How it was measured |
| - | - | - |
| Rollback restore (scenario e) | **272 ms** | The plugin's `VIRTAX_ROLLBACK` stage times itself with Go's monotonic clock in piped's plugin process: from the stage starting, through finding the live machine, reading the recorded point, copying the point's disks, creating the machine from the point and waiting until virtax reports it running (205 ms), to routing the main port to it (2 ms). Logged in the stage log. |
| Canary memory at failure (scenario c) | **228 MiB** (limit 200) | Read from `/proc/meminfo` inside the canary machine over `Inside/Exec`, every 2 s; v2.1 leaks 16 MiB/s. Check 7 failed. |
| Rehearsal, PipeCD run | 14 s (10 s of it stopping the machine) | Stage log timestamps. `sleep` ignored TERM, so each stop waited out virtax's 10 s grace. |
| Rehearsal, after the KILL fix | **2.1–3.9 s** (v2 fail 3.9 s, v2.1 pass 3.6 s, v2.2 pass 2.1 s) | `TestReal` on the same cluster, latest run (after commit `ff079eb` and the review fixes): [integration-run.log](evidence/integration-run.log). |
| Rollback, `TestReal` | 401 ms stage time | Same run; includes removing the new machine. |

## Scenarios through PipeCD

### (a) v1, first deployment

PipeCD chose quick sync for the first deployment (`VIRTAX_POINT` skipped: nothing live; `VIRTAX_PROMOTE` made an empty data disk, the machine and the main port). v1 then answered `PayLane v1, ledger schema 1, 5 payments`; one payment was added through the API, giving 6.

- ![a](evidence/screenshots/a-v1-first-deploy.png) Deployment 82ae6555: quick sync, promote log.
- ![vx a](evidence/screenshots/vx-machines-a.png) `vx machine list` before (no machines) and after (v1 running).

### (b) v2: the rehearsal fails, live is untouched

v2's migration cannot parse rows imported in the old format. The rehearsal booted **v2's image** on a **copy of live's data disk**, on a new network with `egress: none`, and ran `paylane migrate` there:

```
Captured point pnt_2bc61e4d9925b9fe276b of the live machine mch_6de8cd54e9ca10e1bfd9
Copied the live data disk to dsk_81b11c559936dbc1680d
Booted mch_9d58c0eb99ccc38493c6 from the new version 10.33.143.191:5000/paylane:v2 on the sealed network net_b358c7bebb6234a5163d (egress: none), live data at /var/lib/paylane
Running "paylane migrate" in the new version
paylane v2: ledger at /var/lib/paylane is schema "1", this version wants 2
    paylane v2: migration failed: row p3: cannot parse amount "imported:7,20 EUR"
Removed the rehearsal machine, its disks, the point and the network
VIRTAX_REHEARSE failed: rehearsal failed: exit code 1
```

The rollback stage found the main port still on v1 and did nothing else. Afterwards v1 still answered `PayLane v1, ledger schema 1, 6 payments`, and no disk, point or network of the rehearsal was left.

- ![b](evidence/screenshots/b-v2-rehearse-failed.png) Deployment 155b86ac: the failed rehearsal and its log.
- ![b rollback](evidence/screenshots/b-v2-rollback.png) The rollback stage: the main port never moved.
- ![vx b](evidence/screenshots/vx-machines-b.png) `vx machine list` before, during (the rehearsal machine beside live) and after.

### (c) v2.1: rehearsal passes, point captured, canary fails on memory, rollback

```
VIRTAX_REHEARSE  paylane v2.1: ledger at /var/lib/paylane is schema "1", this version wants 2 / migrated 6 rows to schema 2
VIRTAX_POINT     Captured point pnt_100508d05325c38ad4f0 of mch_6de8cd54e9ca10e1bfd9 for rollback
VIRTAX_CANARY    Memory 34 → 68 → 99 → 131 → 166 → 197 MiB, then: check 7: memory 228 MiB is over the 200 MiB limit
VIRTAX_ROLLBACK  The main port still routes to "mch_6de8cd54e9ca10e1bfd9": the new version never served it
                 Released the canary port; removed the new machine mch_37a6bdb0189e2246ba3d
```

- ![c rehearse](evidence/screenshots/c-v2.1-rehearse-passed.png) Deployment 1a1093f4: the rehearsal migrated a copy of the live ledger.
- ![c point](evidence/screenshots/c-v2.1-point.png) The rollback point.
- ![c canary](evidence/screenshots/c-v2.1-canary-failed.png) The canary failing on memory.
- ![c rollback](evidence/screenshots/c-v2.1-rollback.png) The rollback: the old machine kept serving.
- ![vx c](evidence/screenshots/vx-machines-c.png) `vx machine list` before, during the canary and after.

### (d) v2.2: promoted and approved

Rehearsal migrated the copy (6 rows), canary passed 11 checks at 33–34 MiB, promote moved the main port (one `Port/Point` call), removed v1's machine, released the canary port and removed the earlier deployment's rollback point. `WAIT_APPROVAL` was approved by admin in the UI. v2.2 then answered `PayLane v2.2, ledger schema 2, 6 payments`: the live ledger, migrated on start.

- ![d rehearse](evidence/screenshots/d-v2.2-rehearse.png) Deployment 76e13338: rehearsal.
- ![d canary](evidence/screenshots/d-v2.2-canary-passed.png) Canary passed.
- ![d promote](evidence/screenshots/d-v2.2-promote.png) Promote log.
- ![d approved](evidence/screenshots/d-v2.2-approved.png) Approved by admin; deployment SUCCESS.
- ![vx d](evidence/screenshots/vx-machines-d.png) `vx machine list` before, during the canary and after (v2.2 only).

### (e) v2.3 promoted, then rolled back from the point

v2.3 went through every stage and took the main port. During `WAIT_APPROVAL` the deployment was cancelled with **Cancel with Rollback** in the UI. The rollback started a machine from the point captured before the release (v2.2 with its memory and disks) and moved the main port to it:

```
Started mch_38b5b7444aeb8a74fb8a from point pnt_20e4d932e9b847037a06 in 205ms (disk copy, create, until running)
Routed the main port to it in 2ms
Restored point pnt_20e4d932e9b847037a06 as mch_38b5b7444aeb8a74fb8a and routed the main port to it in 272ms
Removed the new machine mch_f057aaeba7e31ae86f34
```

The restored machine answered `PayLane v2.2, ledger schema 2, 6 payments`.

- ![e promote](evidence/screenshots/e-v2.3-promote.png) Deployment b03801a8: v2.3 promoted.
- ![e rollback](evidence/screenshots/e-v2.3-rollback-restore.png) The rollback with its timing; deployment CANCELLED.
- ![vx e](evidence/screenshots/vx-machines-e.png) `vx machine list` before, after promote (v2.3) and after rollback (restored v2.2).
- ![final](evidence/screenshots/vx-final-state.png) Machines, points, disks, ports and networks at the end. The one point left is the rollback point of the cancelled deployment; the next promote removes it.

### Overview

- ![apps](evidence/screenshots/pipecd-applications.png) PipeCD applications list: paylane running commit 1aec3d6 (v2.2) after the rollback.
- ![deployments](evidence/screenshots/pipecd-deployments.png) The five deployments.
- ![tests](evidence/screenshots/go-test.png) `go test ./...` passing.

## The new rehearsal on the real cluster

Checked on the cluster with `vx` and the integration test:

1. **A blank disk is a usable filesystem.** `Disk/Create` gives an ext4 filesystem; with `mount_at` it is mounted at boot (`/dev/vdb /var/lib/paylane ext4 rw`), writable, holding only `lost+found`. The first deployment uses one.
2. **Command override.** Works, but virtax appends the image's CMD to a `command` given without `args`: the rehearsal machine ran `sleep 1000000000 paylane serve`, busybox `sleep` exited 1 and the machine stopped, so exec failed with "init in the machine does not answer". Fixed in `3ce8bb3` (command `sleep`, args `1000000000`).
3. **Block devices with `mount_at` are mounted at boot.** Yes (see 1); the plugin also waits for the mount in `/proc/mounts` before running the command.
4. **A `Disk/Copy` outlives its source point.** Yes: the canary and promoted machines run on data disks copied from a point that is removed right after the copy, and they served the ledger (v2.2 answered with 6 payments after its point was gone).
5. **The rehearsal network is sealed.** From a machine on a new network with `egress: none`, a TCP connection to 1.1.1.1:80 timed out; with `egress: all` on the same network it connected. IPv6: the machine has only a link-local address and no IPv6 route, so IPv6 egress fails with "Network is unreachable" either way. The host's address was not reachable by ping in either case.
6. **No leftovers.** After `TestReal` and after the failed rehearsal through PipeCD, `vx disk list`, `vx point list` and `vx network list` showed nothing of the rehearsal; removing the point frees its frozen disks.

Also found and fixed on the real cluster:

- **Copies missed recent writes** (`3ce8bb3`). A point's disks hold only what the guest has written out; a copy of the data disk used without the point's memory missed writes still in the page cache (the first `TestReal` rehearsal saw an empty ledger). The plugin now runs `sync` in the machine before every capture.
- **Rehearsal took 10 s longer than needed** (`ff079eb`). Stopping the idle `sleep` waited out virtax's grace period; it now stops with KILL (stop time 10.1 s → 0.13 s, measured with `vx machine stop` + `vx machine wait stopped`).

The PipeCD run above used the plugin before `ff079eb`, so its rehearsal logs show the 10 s stop. `TestReal` after it: [integration-run.log](evidence/integration-run.log).

## Notes

- From the cluster host itself, a public port (`10.33.143.191:31828`) did not answer `curl`; the app was checked from inside its machine (`vx machine exec … wget -qO- 127.0.0.1:8080`), and `TestReal` checks it through the public port from a client machine.
- `boxd`'s HTTPS proxy for the machine had sign-in off, which exposed the image registry (port 5000) behind only its own password. Sign-in was turned on (`boxd machine proxy set-auth --auth on`).
- The clips in the demo video are the PipeCD UI recorded headlessly from these same deployments, `vx machine list` replayed at 1.25× from the recording above, and `go test ./...` run under VHS.
