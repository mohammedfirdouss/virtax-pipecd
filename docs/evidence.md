# Evidence: the plugin running through PipeCD on a real virtax cluster

The plugin was run on real clusters four times:

| Run | Date | Cluster | What it covers |
| - | - | - | - |
| [First](#scenarios-through-pipecd) | 30 Dec 2026 | virtax 0.1.27, one node | v1 to v2.3: failed rehearsal, memory canary, promote, rollback |
| [Second](#second-run-dress-rehearsal-error-rate-canary-and-restore) | 30 Dec 2026 | The same | v2.3 to v2.5 and a restore: dress rehearsal, error-rate canary |
| [Third](#third-run-virtax-0130) | 1 Jan 2027 | The same, upgraded to virtax 0.1.30 | A bug found and fixed, then five deployments |
| [Fourth](#fourth-run-two-workers) | 1 Jan 2027 | virtax 0.1.30, two workers | Points captured on one worker and started on the other |

The setup, numbers and scenarios (a) to (e) below are from the first run, except where a row or section says otherwise. Its stage log times are CET (+01:00), and its `vx` captures are UTC.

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
| Rehearsal, after the KILL fix | **2.1–3.9 s** (v2 fail 3.9 s, v2.1 pass 3.6 s, v2.2 pass 2.1 s) | `TestReal` on the same cluster, run after commit `ff079eb` and the review fixes, before the dress rehearsal: [integration-run-before-dress.log](evidence/integration-run-before-dress.log). |
| Rollback, `TestReal` | 401 ms stage time | Same run; includes removing the new machine. |
| Rehearsal with the dress rehearsal, `TestReal` | 5.6–5.7 s (v2.1 5.7 s, v2.2 5.6 s; v2.4 failed at `/receipts` in 5.7 s) | `TestReal` at `a1cda15`, with `rehearse.smoke` on `/healthz` and `/receipts`: [integration-run.log](evidence/integration-run.log). |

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

## Second run: dress rehearsal, error-rate canary and restore

Run on 30 Dec 2026, 15:21–15:35 UTC, on the same cluster and PipeCD, with the plugin built from `feat/live-demo` at `a1cda15` and the PayLane images rebuilt (v2.4 and v2.5 added). Stage log times below are UTC; the screenshots show the same times in CET.

The app config gained three settings (the same ones [`scripts/pipecd/pipecd-up.sh`](../scripts/pipecd/pipecd-up.sh) now writes):

```yaml
      keepPoints: 3
      rehearse:
        smoke:
          - path: /healthz
          - path: /receipts
            contains: receipts
      canary:
        errorRate:
          max: 0.05
          probePath: /
```

Full stage logs, from `pipectl deployment logs`: [pipecd-stage-logs-2.txt](evidence/pipecd-stage-logs-2.txt). `vx machine list` on every change, recorded every 0.5 s: [vx-machine-lists-2.txt](evidence/vx-machine-lists-2.txt). State at the end: [vx-final-state-2.txt](evidence/vx-final-state-2.txt).

Before it, a v2 deployment (753022b3) started from the README's "Try it live" steps was waiting for approval with v2 holding the main port. It was cancelled with rollback in the UI, which restored v2.2 from its point in 277 ms (old plugin). v2 had passed its rehearsal because the live ledger was already at schema 2, so its migration had nothing to do.

### (f) v2.3 released, then v2.4: the dress rehearsal fails, live is untouched

v2.3 went through every stage with the new settings (dress rehearsal 2 requests, canary error rate 0.00% over 110 requests) and was approved (deployment 0730ddea). `VIRTAX_POINT` labelled its point with the version it captured: `Captured point pnt_1d51d047c5411b6e0ba4 of mch_5de17b30ab6b2e702679 (version "v2.2") for rollback`.

v2.4's migration has nothing wrong with it, so a rehearsal that only runs the migration passes it. The dress rehearsal then started v2.4 serving the migrated copy on the sealed network:

```
15:26:18 Running "paylane migrate" in the new version
15:26:18 paylane v2.4: ledger at /var/lib/paylane is schema "2", this version wants 2
         nothing to migrate
15:26:18 The rehearse command passed (exit code 0)
15:26:21 Started mch_5e66bb2c4c5a8818e8f7 serving the new version on the migrated copy, on the sealed network (egress: none)
15:26:21 GET /healthz: 200 OK
15:26:21 GET /receipts answered 500 Internal Server Error: row p5: amount 1050.00 does not fit the 6-character receipt column
15:26:21 Removed the rehearsal machine, its disks, the point and the network
15:26:21 VIRTAX_REHEARSE failed: dress rehearsal failed: GET /receipts answered 500 Internal Server Error, want 200
VIRTAX_ROLLBACK
15:26:24 The main port still routes to "mch_b341bafbedd22445da86": the new version never served it
```

The whole stage took 6 s. Afterwards v2.3 answered `PayLane v2.3, ledger schema 2, 6 payments`, and `vx disk list`, `vx point list` and `vx network list` showed nothing of the rehearsal. The machine list shows the idle machine (`paylane-rehearse-aeee83c4`) replaced by the serving one (`paylane-rehearse-aeee83c4-serve`), then both gone.

- ![f](evidence/screenshots/f-v2.4-dress-rehearsal-failed.png) Deployment aeee83c4: the dress rehearsal failing on `/receipts`.
- ![f rollback](evidence/screenshots/f-v2.4-rollback.png) The rollback stage: the main port never moved.

### (g) v2.5: the error-rate canary fails

v2.5 answers 500 to every 5th counted request. Its dress rehearsal passed (one request to each path), and `VIRTAX_POINT` captured v2.3. The canary then probed it and read its counters:

```
15:28:32 Canary port 10.33.143.191:31801 routes to mch_9f4e8252414a56cc6420
15:28:32 Error rate: counting http_requests_total and http_errors_total from /metrics (now 0 and 0)
15:28:32 Memory 34 MiB of at most 200 MiB
15:28:32 Sent 10 probe requests to /: 8 2xx, 2 5xx
15:28:32 Error rate: 2 of 10 requests failed; waiting for 20 requests
15:28:34 Memory 34 MiB of at most 200 MiB
15:28:34 Sent 10 probe requests to /: 8 2xx, 2 5xx
15:28:34 VIRTAX_CANARY failed: check 2: error rate 20.00% (4 of 20 requests failed) is over the 5.00% limit
VIRTAX_ROLLBACK
15:28:39 The main port still routes to "mch_b341bafbedd22445da86": the new version never served it
15:28:39 Released the canary port 10.33.143.191:31801
15:28:39 Removed the new machine mch_9f4e8252414a56cc6420
```

Memory stayed at 34 MiB, so only the error rate stopped v2.5. The canary failed 2 s after its port was routed, at the first check with the 20 requests `minRequests` asks for.

- ![g](evidence/screenshots/g-v2.5-error-rate-failed.png) Deployment a66f1a59: the canary failing on the error rate.
- ![g rehearse](evidence/screenshots/g-v2.5-dress-rehearsal-passed.png) Its dress rehearsal passing.
- ![g rollback](evidence/screenshots/g-v2.5-rollback.png) The rollback: v2.3 kept serving.

### (h) Restore v2.2, two releases back

Three rollback points were kept: v2.2 (from 0730ddea), v2.3 (from a66f1a59) and an unlabelled one from 753022b3, made by the plugin before versions were labelled. One commit set `image` to `paylane:v2.2` and the pipeline to `VIRTAX_POINT`, `VIRTAX_RESTORE` (deployment 87526995):

```
VIRTAX_POINT
15:31:15 Captured point pnt_3c52c8baff8eb880b473 of mch_b341bafbedd22445da86 (version "v2.3") for rollback
VIRTAX_RESTORE
15:31:19 Started mch_24cec21dff5e4118d945 from point pnt_1d51d047c5411b6e0ba4 in 208ms (disk copy, create, until running)
15:31:19 Routed the main port to it in 2ms
15:31:19 Restored point pnt_1d51d047c5411b6e0ba4 (version v2.2) as mch_24cec21dff5e4118d945 and routed the main port to it in 272ms
15:31:19 Main port 10.33.143.191:31828 routes to mch_24cec21dff5e4118d945
15:31:20 Removed the old machine mch_b341bafbedd22445da86
15:31:20 Removed the rollback point pnt_fe6f4bfe25638dabaf7f (version "", deployment 753022b3-20a2-4b00-a9c9-e12de818d1ca): 3 are kept
```

The restored machine carries `pipecd-version: v2.2` and answered `PayLane v2.2, ledger schema 2, 6 payments`. The 272 ms is timed the same way as the rollback in scenario (e). The next commit put the release pipeline back with `image` v2.2; that deployment (607aa413) passed every stage, was approved, and left v2.2 live with three points kept (v2.3, v2.3, v2.2).

- ![h](evidence/screenshots/h-restore.png) Deployment 87526995: `VIRTAX_POINT` then `VIRTAX_RESTORE`, with its timing.
- ![deployments 2](evidence/screenshots/pipecd-deployments-2.png) The deployments of both runs.
- ![apps 2](evidence/screenshots/pipecd-applications-2.png) paylane at the end of the second run: running commit a2ff369 (v2.2).

## Third run: virtax 0.1.30

Run on 1 Jan 2027 (UTC) on the same cluster, after upgrading it from virtax 0.1.27 to 0.1.30: [upgrade-0.1.30.txt](evidence/upgrade-0.1.30.txt).

**Before the fix, 3 of 4 `TestReal` runs failed**, each at the first canary check (v2.2 in runs 1 and 2, v2.1 in run 4):

```
VIRTAX_CANARY: FAILED: check 1: tunnel to mch_6b911d49bfbf2b752f02:8080: rpc error: code = NotFound desc = nothing listens there inside the machine
```

The fault was in the plugin. virtax reports a machine as running before the app in it has opened its port, and the canary made its first check without waiting for the app, so a good version could fail. Run 3 passed, probably because the app was up in time. Logs: [1](evidence/integration-run-0.1.30-try1.log), [2](evidence/integration-run-0.1.30-try2.log), [3](evidence/integration-run-0.1.30-try3.log), [4](evidence/integration-run-0.1.30-try4.log).

The fix (`05da564`) makes `VIRTAX_CANARY` and `VIRTAX_PROMOTE` wait until something in the machine listens on the app's port before they route a port to it. **After the fix, 6 of 6 runs passed**, 74 to 75 s each: [integration-run-0.1.30-fixed.log](evidence/integration-run-0.1.30-fixed.log).

The plugin with the fix then ran five deployments through PipeCD. Stage logs: [pipecd-stage-logs-0.1.30.txt](evidence/pipecd-stage-logs-0.1.30.txt). State at the end: [vx-final-state-0.1.30.txt](evidence/vx-final-state-0.1.30.txt).

| Deployment | Result |
| - | - |
| 642a1e2b, v2.4 | The dress rehearsal failed: `GET /receipts answered 500`. The main port never moved, v2.2 kept serving, and nothing of the rehearsal was left. |
| d83a4e9c, `VIRTAX_RESTORE` to v2.2 | Started from a point captured on virtax 0.1.27, in 677 ms. |
| 33f5d0bf, v2.3 | Passed every stage (11 canary checks, 0 of 110 requests failed), and was approved. |
| 6d3d9454, `VIRTAX_RESTORE` to v2.2 | Started from the point captured before v2.3, on 0.1.30, in 475 ms. |
| 0b2d1b3d, v2.2 | The release pipeline put back. Passed every stage and was approved; v2.2 is live. |

**A point captured on 0.1.27 starts on 0.1.30.** The restored machine answered `PayLane v2.2, ledger schema 2, 6 payments`, and its uptime was 866 s when it was 68 s old, so it carried on from the memory in the point and did not boot again. This was tried with one point.

Both restores took longer than the 272 ms of the second run. The cause was not looked into. In the six `TestReal` runs, restoring the point and routing the main port took 166 to 210 ms.

The stage log does not say how long the new wait took. v2.5 (the error-rate canary) was not released again in this run. `VIRTAX_ROLLBACK` ran through PipeCD only for v2.4, where the main port had not moved; `TestReal` covers the rollback after promote.

- ![i v2.4](evidence/screenshots/i-0.1.30-v2.4-dress-rehearsal-failed.png) v2.4: the dress rehearsal failing on `/receipts`.
- ![i v2.4 rollback](evidence/screenshots/i-0.1.30-v2.4-rollback.png) Its rollback stage: the main port never moved.
- ![i restore 0.1.27](evidence/screenshots/i-0.1.30-restore-point-from-0.1.27.png) The restore from the 0.1.27 point.
- ![i canary](evidence/screenshots/i-0.1.30-v2.3-canary.png) v2.3: the canary passing.
- ![i promote](evidence/screenshots/i-0.1.30-v2.3-promote.png) v2.3: promote.
- ![i approved](evidence/screenshots/i-0.1.30-v2.3-approved.png) v2.3: approved by admin.
- ![i restore](evidence/screenshots/i-0.1.30-restore-v2.2.png) The restore from v2.3 back to v2.2.
- ![i v2.2](evidence/screenshots/i-0.1.30-v2.2-approved.png) The release pipeline put back, v2.2 approved.
- ![i deployments](evidence/screenshots/i-0.1.30-deployments.png) The five deployments of this run, above those of 30 Dec.
- ![i apps](evidence/screenshots/i-0.1.30-applications.png) paylane at the end: running commit 2ec40d4 (v2.2).

## Fourth run: two workers

Run on 1 Jan 2027 (UTC) on a new virtax 0.1.30 cluster with two workers. The aim was to see a point captured on one worker start on the other.

### Setup

- **Hosts**: three virtual machines on one physical host. `vx2-ctl` (2 vCPU, 6 GiB) runs the control node, the ingress node, the pool store, the image registry and PipeCD. `vx2-w0` and `vx2-w1` (3 vCPU, 11 GiB each) run `worker-0` and `worker-1`. The sizes were read from the host's QEMU processes.
- **Shared storage**: one S3-compatible store (versitygw) on `vx2-ctl`, as a single copy.
- **Files**: [`scripts/two-workers/`](../scripts/two-workers).
- **Placement was forced.** The plugin does not choose workers; virtax places each machine. To make points cross between workers, before each step `vx node exclude` or `include` set which worker could take new machines. The marks in the machine lists say when.
- **Plugin**: built from `a7c55b0` for the first six deployments, and from `2c52726` for the last two.

Logs: [stage logs](evidence/pipecd-stage-logs-two-workers.txt), [machine, point, disk, port and node lists](evidence/vx-machine-lists-two-workers.txt) on every change, [nodes, hand tests, state at the end and client requests](evidence/two-workers-nodes.txt), [test runs](evidence/integration-run-two-workers.log). Log times are UTC; the PipeCD screenshots show +01:00.

### Releases through PipeCD

"Captured on" is the worker of the live machine whose point was used. "Started on" is the worker of the machines made from that point or from its data disk.

| Deployment | Time | What happened | Captured on | Started on |
| - | - | - | - | - |
| b057aaf5, v1 | 10:02 | First deployment; nothing to capture. | none | worker-0 |
| e472ef43, v2.2 | 10:03–10:04 | Rehearsed (14 s), passed 11 canary checks, promoted and approved. | worker-0 | worker-1 |
| f500e5ad, v2.3 | 10:06–10:08 | Promoted on worker-1, then cancelled with rollback. v2.2 was restored from its point and the main port routed to it in **1.112 s** (1.025 s to start the machine, 4 ms to route). | worker-1 | worker-1 (v2.3), **worker-0** (rollback) |
| 54565f5e, v2.4 | 10:12 | The dress rehearsal failed: `GET /receipts answered 500`. The main port did not move. | worker-0 | worker-1 |
| 0b939509, `VIRTAX_RESTORE` to v1 | 10:14 | Restored and routed in **1.105 s**. | worker-0 | worker-1 |
| aedc516b, `VIRTAX_RESTORE` to v2.2 | 10:15 | Restored and routed in **908 ms**. | worker-0 | worker-1 |
| 4a89f695, v2.4 | 10:30 | The dress rehearsal failed the same way. The lists taken afterwards show no machine, point, disk or network of the rehearsal. | worker-1 | worker-0 |
| 311a98cf, v2.2 | 10:31–10:32 | Rehearsed (12 s), passed 11 canary checks, promoted and approved. | worker-1 | worker-0 |

The main port stayed `192.168.77.12:30980` throughout. Asked from the physical host, outside the cluster, it answered with the expected version after each of these deployments except the first. A payment made on v2.2 on worker-1 was still there after the rollback to worker-0 (`PayLane v2.2, ledger schema 2, 6 payments`).

### Integration tests

`TestRealTwoWorkers` releases v2.2 from worker-0 to worker-1, then rolls v2.3 back to worker-0 from a point captured on worker-1.

| Runs | Plugin | Result |
| - | - | - |
| 1 | `a7c55b0` | **Failed**: `wget: download timed out` |
| 2–4 | `a7c55b0` | Passed |
| 5 | `d41cdd4` | Passed. The exit line is missing because the loop was stopped after this run. |
| 6–8 | `2c52726` | Passed |

**Run 1 failed on the cluster's layout, not on the plugin.** The public ports were on `192.168.77.10`, the control node's own address, and virtax lets no machine reach a node's own address. The test's client is a machine, so its request timed out. A request from outside the cluster to a port on that address had worked. The ports were given an address of their own, `192.168.77.12`, and the next 7 runs passed.

In those 7 runs, restoring the point on the other worker and routing the main port took **800 ms to 1.075 s**.

`TestReal`, which does not force placement, passed 2 of 2 runs on `2c52726`. Its rollbacks restored on worker-0 a point captured on worker-0, in 1.219 s and 1.265 s. So restores on this cluster were about as slow without crossing workers.

### By hand with `vx`

One machine on each worker, on the same network. Each was captured and started on the other worker:

| Captured on | Started on | Capture | Until the point was ready | Disk copy, create, until running |
| - | - | - | - | - |
| worker-0 | worker-1 | 14 ms | 746 ms more | 830 ms |
| worker-1 | worker-0 | 17 ms | 805 ms more | 1012 ms |

The times include the `vx` calls. Both copies carried on from the captured memory: a file in `/dev/shm` was there, the uptime continued (15.42 s before the capture, 16.00 s in the copy; 14.45 s and 15.13 s the other way), and a 20 MiB file had the same checksum. The two machines also reached each other across workers, by ping and by a 20 MiB download in each direction (0.37 s and 0.40 s).

### Screenshots

- ![tw nodes](evidence/screenshots/tw-nodes.png) The nodes. Saved `vx node list` output rendered as an image, not a terminal capture.
- ![tw rehearse](evidence/screenshots/tw-p2-rehearse-cross.png) e472ef43: v1 is captured on worker-0 and v2.2 rehearsed on worker-1.
- ![tw promote](evidence/screenshots/tw-p2-promote-cross.png) e472ef43: the main port moves to worker-1.
- ![tw point](evidence/screenshots/tw-p3-point.png) f500e5ad: the rollback point, captured on worker-1.
- ![tw rollback](evidence/screenshots/tw-p3-rollback-cross.png) f500e5ad: that point started on worker-0.
- ![tw v2.4](evidence/screenshots/tw-p4-dress-rehearsal-failed.png) 54565f5e: the dress rehearsal failing on worker-1.
- ![tw restore](evidence/screenshots/tw-p5-restore-cross.png) 0b939509: v1, captured on worker-0, restored on worker-1.
- ![tw v2.4 again](evidence/screenshots/tw-p6-dress-rehearsal-failed-2c52726.png) 4a89f695: the dress rehearsal failing on worker-0.
- ![tw deployments](evidence/screenshots/tw-deployments.png) The eight deployments.
- ![tw machines](evidence/screenshots/tw-vx-machines.png) Machines during the release of v2.2 and the rollback of v2.3. Saved `vx machine list` output rendered as an image, not a terminal capture.

### What this does not show

- **Surviving the loss of a server.** All hosts were on one physical host and the store was a single copy. Stopping a worker was not tried.
- **Moving or draining a running machine.** Not tried.
- **Which worker virtax picks by itself in a release.** Placement was forced in every PipeCD release.
- **The cost of crossing workers.** About 1 s here against 272 ms on the single node is not a like-for-like comparison: the storage, the hosts and the nesting of virtual machines differ.
- **The wait for a held disk.** The plugin retries when virtax says a worker has not let go of a disk yet. No log of this run shows that happening, so only the unit tests cover it.
- **v2.1 and v2.5 through PipeCD.** Neither was released in this run. `TestReal` covers v2.1's memory limit.

## Checks of the rehearsal on the first cluster

Checked on 30 Dec 2026, on the single-node cluster, with `vx` and the integration test:

1. **A blank disk is a usable filesystem.** `Disk/Create` gives an ext4 filesystem; with `mount_at` it is mounted at boot (`/dev/vdb /var/lib/paylane ext4 rw`), writable, holding only `lost+found`. The first deployment uses one.
2. **Command override.** Works, but virtax appends the image's CMD to a `command` given without `args`: the rehearsal machine ran `sleep 1000000000 paylane serve`, busybox `sleep` exited 1 and the machine stopped, so exec failed with "init in the machine does not answer". Fixed in `3ce8bb3` (command `sleep`, args `1000000000`).
3. **Block devices with `mount_at` are mounted at boot.** Yes (see 1); the plugin also waits for the mount in `/proc/mounts` before running the command.
4. **A `Disk/Copy` outlives its source point.** Yes: the canary and promoted machines run on data disks copied from a point that is removed right after the copy, and they served the ledger (v2.2 answered with 6 payments after its point was gone).
5. **The rehearsal network is sealed.** From a machine on a new network with `egress: none`, a TCP connection to 1.1.1.1:80 timed out; with `egress: all` on the same network it connected. IPv6: the machine has only a link-local address and no IPv6 route, so IPv6 egress fails with "Network is unreachable" either way. The host's address was not reachable by ping in either case.
6. **No leftovers.** After `TestReal` and after the failed rehearsal through PipeCD, `vx disk list`, `vx point list` and `vx network list` showed nothing of the rehearsal; removing the point frees its frozen disks.

Also found and fixed on the real cluster:

- **Copies missed recent writes** (`3ce8bb3`). A point's disks hold only what the guest has written out; a copy of the data disk used without the point's memory missed writes still in the page cache (the first `TestReal` rehearsal saw an empty ledger). The plugin now runs `sync` in the machine before every capture.
- **Rehearsal took 10 s longer than needed** (`ff079eb`). Stopping the idle `sleep` waited out virtax's grace period; it now stops with KILL (stop time 10.1 s → 0.13 s, measured with `vx machine stop` + `vx machine wait stopped`).

The first PipeCD run used the plugin before `ff079eb`, so its rehearsal logs show the 10 s stop. `TestReal` after it: [integration-run-before-dress.log](evidence/integration-run-before-dress.log).

## Notes

- From the cluster host itself, a public port (`10.33.143.191:31828`) did not answer `curl`; the app was checked from inside its machine (`vx machine exec … wget -qO- 127.0.0.1:8080`), and `TestReal` checks it through the public port from a client machine.
- `boxd`'s HTTPS proxy for the machine had sign-in off, which exposed the image registry (port 5000) behind only its own password. Sign-in was turned on (`boxd machine proxy set-auth --auth on`).
- The clips in the demo video are the PipeCD UI recorded headlessly from these same deployments, `vx machine list` replayed at 1.25× from the recording above, and `go test ./...` run under VHS.
