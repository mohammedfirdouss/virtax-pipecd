# virtax-pipecd

[![check](https://github.com/mohammedfirdouss/virtax-pipecd/actions/workflows/check.yml/badge.svg)](https://github.com/mohammedfirdouss/virtax-pipecd/actions/workflows/check.yml)

A [PipeCD](https://github.com/pipe-cd/pipecd) plugin that deploys apps running as [virtax](https://docs.virtax.dev) microVMs. Each release goes through these steps:

1. **Rehearse.** The new version is tested on a copy of production data, on a network with no outbound access.
2. **Canary.** The new version runs on its own port and is checked.
3. **Promote.** Traffic moves to the new version in one API call.
4. **Roll back if needed.** The old version comes back from a snapshot. This took 0.27 seconds on a single-node cluster, and 1.1 seconds on another cluster where the snapshot was taken on one worker and started on a second.

The repository also contains a Go client for the virtax API. virtax has no official Go SDK.

Built for the [virtax holiday hackathon](https://virtax.dev/hackathon/) (21 Dec 2026 – 2 Jan 2027).

![PipeCD stopping a release: VIRTAX_REHEARSE ran v2's migration on a copy of the live ledger and it failed, so the main port never moved](docs/evidence/screenshots/b-v2-rehearse-failed.png)

*A real deployment in PipeCD. The rehearsal ran v2's migration on a copy of production data, the migration failed on old rows, and the release stopped before any user traffic moved.*

Terms used below:

- **Point**: a virtax snapshot of a machine's memory and disks.
- **Worker**: a host in a virtax cluster that runs the machines.
- **piped**: the PipeCD agent. It watches the app's Git repository and runs each deployment.
- **Main port** and **canary port**: the public virtax ports for the live version and for the version being checked.

## The problem

A release can pass every test and still break in production, because production data is not test data. A migration that works on fixtures can fail on rows written years ago.

The usual fix is a staging copy of the database. Staging copies are slow to make, go stale, and are rarely identical to production.

virtax can capture a running machine as a point in milliseconds, and copy its disks just as fast. This plugin uses that to test every release against a fresh copy of production data, taken seconds before the release.

## How a release works

The plugin adds six stages to PipeCD.

| Stage | What it does |
| --- | --- |
| `VIRTAX_REHEARSE` | 1. Captures a point of the live machine.<br>2. Copies the point's data disk.<br>3. Boots the **new** image with that copy mounted, on a new network with outbound traffic blocked.<br>4. Runs `rehearse.command`, for example a database migration.<br>5. If `rehearse.smoke` is set, starts the new version serving (with its `args`) on the migrated copy, on the same sealed network, and sends it each listed HTTP request.<br>6. Fails the deployment if the command exits non-zero or a request gets the wrong answer.<br>7. Deletes the machines, disks, point and network either way.<br>The live machine is never changed. |
| `VIRTAX_POINT` | Captures a point of the live machine and records its ID for rollback. The point is labelled with the version (image tag) the live machine runs. |
| `VIRTAX_CANARY` | Starts the new version on a copy of the live data disk and routes a separate canary port to it. Checks it every `interval` for `duration` with:<br>- an HTTP GET to `httpPath`<br>- an optional `command` run inside the machine<br>- a memory limit (`maxMemoryMiB`)<br>- an error rate limit (`errorRate.max`), from request counters the app exposes, while the plugin sends the canary probe requests |
| `VIRTAX_PROMOTE` | Points the main port at the new machine with one `Port/Point` call. Then removes the old machine and the canary port, and keeps the newest rollback point of each of the newest `keepPoints` versions. |
| `VIRTAX_RESTORE` | Brings back an earlier release: starts a machine from the newest kept point of the version in `image` and points the main port at it. Fails before changing anything if no kept point has that version. See [Going back further](#going-back-further). |
| `VIRTAX_ROLLBACK` | Added by PipeCD when a stage fails or a deployment is cancelled with rollback.<br>- If the new version never took the main port, it only removes the new machine.<br>- Otherwise it starts a machine from the recorded point and points the main port back at it. |

The **live machine** is whatever the main port points to. The plugin asks virtax on every stage, so its view cannot drift from what users see.

Every stage can be re-run safely. Resources are found by label before anything new is created.

```mermaid
flowchart LR
  live["live machine (v1)"] -- capture point, copy data disk --> reh["v2 image + data copy<br/>sealed network"]
  reh -- migration and smoke requests pass --> can["v2 on canary port"]
  reh -- migration or a smoke request fails --> stop["deployment fails<br/>v1 untouched"]
  can -- checks pass --> main["main port → v2"]
  can -- checks fail --> rb1["remove v2<br/>v1 still serving"]
  main -- cancelled / later failure --> rb2["restore v1 from point<br/>main port → v1"]
```

### Going back further

`VIRTAX_ROLLBACK` only undoes the current deployment. To go back two or three releases, commit an app config with the earlier tag in `image` and this pipeline:

```yaml
  pipeline:
    stages:
      - name: VIRTAX_POINT     # so the restore itself can be rolled back
      - name: VIRTAX_RESTORE
```

PipeCD deploys it like any other commit, and Git and the PipeCD UI both show the restored version. The restored machine has the data it had when its point was captured; later writes are not in it. [`plugin/README.md`](plugin/README.md#going-back-to-an-earlier-release) explains the design.

## Results on a real cluster

All six stages ran through PipeCD on a real virtax 0.1.27 cluster on 30 Dec 2026, including the dress rehearsal (`rehearse.smoke`), the error-rate canary (`canary.errorRate`) and `VIRTAX_RESTORE`. That was two runs on the same day, and the table below covers both. The stages ran again on virtax 0.1.30 on 1 Jan 2027, without the v2.5 release ([third run](docs/evidence.md#third-run-virtax-0130)). The demo app was **PayLane**, a small payment ledger that keeps its data on a separate disk ([`demo/paylane`](demo/paylane)).

| Release | What happened |
| --- | --- |
| v1 | First deployment. An empty data disk, a machine and the main port were created. |
| v2 | The rehearsal ran v2's migration on a copy of the live ledger, and it failed (`cannot parse amount "imported:7,20 EUR"`). The main port never moved, v1 kept serving, and nothing was left behind. |
| v2.1 | The rehearsal passed. The canary failed at 228 MiB against a 200 MiB limit. The new machine was removed and v1 kept serving. |
| v2.2 | The rehearsal, canary and promote all passed, and the release was approved in the PipeCD UI. v2.2 serves the migrated live ledger. |
| v2.3 | Promoted, then cancelled with rollback. v2.2 was restored from the point and the main port moved back to it in **272 ms**. In the second run, v2.3 was released again and approved, so it was live for v2.4 and v2.5. |
| v2.4 | The migration passed, then the dress rehearsal started v2.4 serving the migrated copy and `GET /receipts` answered 500 (`row p5: amount 1050.00 does not fit the 6-character receipt column`). The main port never moved, v2.3 kept serving, and the rehearsal machines, disks, point and network were removed. |
| v2.5 | The dress rehearsal passed. The error-rate canary failed at check 2: `error rate 20.00% (4 of 20 requests failed) is over the 5.00% limit`. The canary was removed and v2.3 kept serving. |
| Restore to v2.2 | A commit set `image` to v2.2 with the pipeline `VIRTAX_POINT`, `VIRTAX_RESTORE`. v2.2 was started from its kept point (two releases back) and the main port moved to it in **272 ms**. The next commit put the release pipeline back. |

| Measurement | Value |
| --- | --- |
| Rollback: restore from point and re-route the main port | **272 ms** (205 ms to start the machine, 2 ms to re-route) |
| Rehearsal: capture, copy, boot, migrate, clean up | **2.1–3.9 s** (integration test); 14 s in the PipeCD run, before a fix that cut 10 s off stopping the machine |
| Promote: re-route the main port, remove the old machine | 239 ms (integration test) |
| Restore an earlier release from a kept point and re-route the main port | **272 ms** (208 ms to start the machine, 2 ms to re-route) |
| Dress rehearsal: migrate, then start the new version on the copy and send 2 requests | 5.6–5.7 s (integration test); 6 s in the PipeCD run |
| Error-rate canary: from the canary port routing to the failing check | 2 s (2 checks, 20 probe requests) |

### Screenshots from the run

All screenshots are from the real cluster, taken in the PipeCD UI.

| | |
| --- | --- |
| ![v2.1 canary failing on memory](docs/evidence/screenshots/c-v2.1-canary-failed.png) | ![v2.4 dress rehearsal failing on GET /receipts](docs/evidence/screenshots/f-v2.4-dress-rehearsal-failed.png) |
| **Canary (v2.1).** Memory climbs past the 200 MiB limit at check 7, and the canary is removed. | **Dress rehearsal (v2.4).** The migration passes, but `GET /receipts` answers 500 on the migrated live rows. |
| ![v2.5 error-rate canary failing](docs/evidence/screenshots/g-v2.5-error-rate-failed.png) | ![v2.3 rolled back from its point in 272 ms](docs/evidence/screenshots/e-v2.3-rollback-restore.png) |
| **Error-rate canary (v2.5).** 4 of 20 requests fail, which is over the 5% limit. | **Rollback (v2.3).** v2.2 is restored from its point, and the main port moves back in 272 ms. |
| ![v2.2 restored with VIRTAX_RESTORE](docs/evidence/screenshots/h-restore.png) | ![PipeCD deployments list](docs/evidence/screenshots/pipecd-deployments-2.png) |
| **Restore.** An earlier release (v2.2) is brought back from its kept point. | **Every deployment** from the run, as listed in PipeCD. |

### On two workers

On 1 Jan 2027 the plugin ran on a virtax 0.1.30 cluster with two workers, so that a release could be captured on one worker and started on the other. Eight PipeCD deployments ran there.

The plugin does not choose workers: virtax places each new machine. For this test, we limited which worker could take new machines before each step, to make sure points crossed between the two.

| Step | Captured on | Started on | Time |
| --- | --- | --- | --- |
| Release v2.2: rehearse, canary, promote | worker-0 | worker-1 | 14 s for the rehearsal |
| Roll v2.3 back to v2.2 from its point | worker-1 | worker-0 | **1.112 s** |
| Restore v1 from its kept point | worker-0 | worker-1 | **1.105 s** |
| Restore v2.2 from its kept point | worker-0 | worker-1 | **908 ms** |

The app kept the same address throughout. The integration test for two workers failed once, because of how the cluster's addresses were set up, and then passed 7 times in a row.

These times can't be compared directly with the 272 ms above: the storage and the hosts were different.

![The rollback of v2.3: a point captured on worker-1 is started on worker-0, and the main port moves to it in 1.112 s](docs/evidence/screenshots/tw-p3-rollback-cross.png)

*The rollback of v2.3. The point was captured on worker-1 and started on worker-0.*

Details, and what this run does not show: [fourth run](docs/evidence.md#fourth-run-two-workers).

### Evidence

[`docs/evidence.md`](docs/evidence.md) has the method behind each number, every stage log, and 50 images of the PipeCD UI, `vx` output and test output.

## Quick start

### Requirements

- Go 1.27.4 or later
- A virtax cluster and an API key (`vx key create`). One server is enough: Linux with KVM and kernel 6.17 or later. See the [virtax quickstart](https://docs.virtax.dev/quickstart). This plugin was tested on x86-64, with virtax 0.1.27 and 0.1.30.
- A PipeCD v1 control plane and piped (tested with v0.57.0)

### Build and test

```sh
make check                        # go build, go vet, go test
go build -o virtax-plugin ./plugin
```

The unit tests run every stage against an in-memory virtax served over gRPC.

The integration test runs PayLane v1, v2, v2.1, v2.2 and v2.4 against a real cluster:

```sh
VIRTAX_ADDRESS=10.0.0.10:7400 VIRTAX_API_KEY=... \
VIRTAX_REGISTRY_CREDENTIAL=rgc_... PAYLANE_IMAGE=10.0.0.10:5000/paylane \
go test -tags integration -run TestReal -v -timeout 30m ./plugin
```

It needs the PayLane images in a registry the cluster can pull from (`demo/paylane/build.sh`).

On a cluster with two workers, `TestRealTwoWorkers` releases v2.2 from one worker to the other, then rolls v2.3 back to the first worker. Add `VIRTAX_WORKERS` with the two worker names, and run nothing else on the cluster meanwhile:

```sh
VIRTAX_WORKERS=worker-0,worker-1 VIRTAX_ADDRESS=10.0.0.10:7400 VIRTAX_API_KEY=... \
VIRTAX_REGISTRY_CREDENTIAL=rgc_... PAYLANE_IMAGE=10.0.0.10:5000/paylane \
go test -tags integration -run TestRealTwoWorkers -v -timeout 30m ./plugin
```

[`scripts/two-workers/`](scripts/two-workers) sets up such a cluster.

### Reproduce the demo on one machine

These are the steps used for the end-to-end run. They expect a single Linux host with virtax, Docker and `vx` installed, and the virtax API key in `~/virtax-cluster/.virtax-state/api-key`. If the key file is in another directory, set `VIRTAX_STATE` to that directory for both scripts.

Before you start, build these from the PipeCD v0.57.0 source, with `GOTOOLCHAIN=go1.26.2` (v0.57.0 does not build with Go 1.27):

| Binary | Put it at |
| --- | --- |
| `pipedv1` | `~/piped/pipedv1` |
| `waitapproval` plugin | `~/piped/waitapproval` |
| [`scripts/pipecd/cpinit.go`](scripts/pipecd/cpinit.go) | `~/pipecd-cp/bin/cpinit` |
| this plugin (`go build ./plugin`) | `~/piped/virtax-plugin` |

Copy [`scripts/pipecd/envoy-config.yaml`](scripts/pipecd/envoy-config.yaml) to `~/pipecd-cp/envoy/envoy-config.yaml`.

Then, from a checkout of this repo:

1. Set up the cluster:

   ```sh
   ADDR=<host address> scripts/cluster-setup.sh
   ```

   This starts a private image registry, saves its credential in virtax, and pushes the seven PayLane images. It prints the registry credential ID.

2. Start PipeCD:

   ```sh
   ADDR=<host address> REGISTRY_CREDENTIAL=<id from step 1> scripts/pipecd/pipecd-up.sh
   ```

   This starts the PipeCD control plane (Docker Compose), a local git repo for the app config, and piped with this plugin.

3. Register the app with `cpinit addapp`. The usage is at the top of [`scripts/pipecd/cpinit.go`](scripts/pipecd/cpinit.go). This step is needed because `pipectl` v0.57 cannot set plugin deploy targets.

4. Release a version with `demo/release.sh <tag>` (see [Try it live](#try-it-live)).

The scripts generate all passwords and keys on the host, and none are stored in this repo. The PipeCD UI listens on `127.0.0.1:8080` only, so reach it over an SSH tunnel.

### Try it live

Once the demo is running, each PayLane release shows a different outcome in the PipeCD UI.

1. Open a tunnel from your machine to the UI:

   ```sh
   ssh -N -L 18080:127.0.0.1:8080 <host>
   ```

2. Go to http://localhost:18080. Use project `virtax` and user `admin`. The password is in `~/pipecd-cp/admin-password` on the host.

3. On the host, release a version:

   ```sh
   demo/release.sh v2
   ```

   The script changes the image tag in the app config and pushes the commit. piped starts a deployment within a minute.

| Command | What you see in **Deployments** |
| --- | --- |
| `demo/release.sh v2` | `VIRTAX_REHEARSE` fails: the migration cannot read the old rows. The main port never moves. This needs a live ledger still at schema 1: once v2.1 or later has been promoted, v2's migration has nothing to do and v2 passes. |
| `demo/release.sh v2.1` | The rehearsal passes. `VIRTAX_CANARY` fails when memory goes over 200 MiB, and the canary is removed. |
| `demo/release.sh v2.2` | All stages pass. `WAIT_APPROVAL` waits for you to click **Approve**. |
| `demo/release.sh v2.3`, then **Cancel with Rollback** | `VIRTAX_ROLLBACK` restores v2.2 from its point and logs how long the restore and route took. |
| `demo/release.sh v2.4` | The migration passes, then the dress rehearsal fails: `GET /receipts` answers 500 on the copy of the live ledger. The main port never moves. |
| `demo/release.sh v2.5` | The rehearsal passes. `VIRTAX_CANARY` fails when the error rate goes over 5%, and the canary is removed. |

After a host reboot, run `scripts/cluster-setup.sh` again. It restores the firewall rules that let the microVMs serve traffic.

### Configure piped

```yaml
apiVersion: pipecd.dev/v1beta1
kind: Piped
spec:
  plugins:
    - name: virtax
      port: 7002
      url: file:///path/to/virtax-plugin
      deployTargets:
        - name: virtax
          config:
            address: 10.0.0.10:7400       # virtax control API
            plaintext: true               # false: TLS (set caFile for a private CA)
            apiKeyEnv: VIRTAX_API_KEY     # env var holding the API key
            network: web                  # network name (created if missing) or net_... ID
            # registryCredential: rgc_... # for images in a private registry
```

piped only needs to reach the virtax control API. Health checks run through `Inside/Tunnel` and `Inside/Exec`.

### Configure the app

```yaml
apiVersion: pipecd.dev/v1beta1
kind: Application
spec:
  name: paylane
  pipeline:
    stages:
      - name: VIRTAX_REHEARSE
      - name: VIRTAX_POINT
      - name: VIRTAX_CANARY
      - name: VIRTAX_PROMOTE
  plugins:
    virtax:
      name: paylane
      image: registry.example.com/paylane:v2.2
      port: 8080
      args: ["paylane", "serve"]
      data:
        mountAt: /var/lib/paylane
      rehearse:
        command: ["paylane", "migrate"]
        smoke:
          - path: /healthz
          - path: /receipts
            contains: receipts
      canary:
        httpPath: /healthz
        maxMemoryMiB: 200
        errorRate:
          max: 0.05
          probePath: /
```

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `name` | yes | | App name. Used in labels and machine names. |
| `image` | yes | | OCI image of the version to release. |
| `port` | yes | | Port the app listens on inside the machine. |
| `cpus` | no | `1` | vCPUs per machine. |
| `memoryMiB` | no | `512` | Memory per machine. |
| `args` | no | image CMD | Arguments passed to the image entrypoint. |
| `keepPoints` | no | `3` | How many versions keep a rollback point (the newest point of each). Sets how many earlier releases `VIRTAX_RESTORE` can bring back. |
| `data.mountAt` | with `rehearse` | | Where the app keeps its state. Must be an absolute path. |
| `data.sizeMiB` | no | `1024` | Size of the empty data disk created on the first deployment. |
| `rehearse.command` | with `rehearse` | | Command run in the new version against the copied data. |
| `rehearse.timeout` | no | `5m` | Time limit for the rehearse command, and a separate one for the smoke requests. |
| `rehearse.smoke` | no | | HTTP requests sent to the new version while it serves the migrated copy. Without it, only the command runs. |
| `rehearse.smoke[].path` | with `smoke` | | Request path, starting with `/`. May include a query. |
| `rehearse.smoke[].method` | no | `GET` | `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE` or `OPTIONS`. Requests have no body. |
| `rehearse.smoke[].status` | no | `200` | Status the answer must have. |
| `rehearse.smoke[].contains` | no | | Text the answer's body must contain. |
| `canary.httpPath` | no | | Path for the HTTP health check. |
| `canary.command` | no | | Command run inside the machine on each check. |
| `canary.duration` | no | `1m` | How long the checks must keep passing. |
| `canary.interval` | no | `5s` | Time between checks. |
| `canary.maxMemoryMiB` | no | | Fail the canary if used memory goes above this. |
| `canary.errorRate.max` | with `errorRate` | | Fail the canary if more than this share of its requests fail, from 0 to below 1 (`0.05` is 5%). |
| `canary.errorRate.probePath` | no | | Path the plugin GETs on every check, so the canary gets requests. Without it, only requests from elsewhere count. |
| `canary.errorRate.probeRequests` | no | `10` | Probe requests per check. |
| `canary.errorRate.minRequests` | no | `20` | Requests needed before the rate counts. Fewer by the last check fails the canary. |
| `canary.errorRate.metricsPath` | no | `/metrics` | Where the app serves its counters in the Prometheus text format. |
| `canary.errorRate.requestsMetric` | no | `http_requests_total` | Counter of all requests. Its series are summed. |
| `canary.errorRate.errorsMetric` | no | `http_errors_total` | Counter of failed requests. Its series are summed. |

**Error rate.** The canary port gets no share of real traffic, so the plugin sends it `probeRequests` GETs to `probePath` on every check. The app's own counters decide, read before the first check and after each one; the rate is the increase in errors over the increase in requests. Probes cover one path, so a version that fails only on rare requests can still pass. See [`plugin/README.md`](plugin/README.md#stages) for the details.

**Image requirements.** The image must contain `sleep`, `cat` and `sync`, which any busybox or distro base has. The app must keep its state under `data.mountAt` and migrate that data on start.

## Go client for the virtax API

[`virtax/`](virtax) is a thin Go client for the virtax gRPC control API.

- [`virtax/gen`](virtax/gen) contains Go code generated for all 21 control services, from the virtax 0.1.30 protobuf files in [`virtax/proto`](virtax/proto). Run [`virtax/gen.sh`](virtax/gen.sh) to regenerate it.
- `virtax.Dial` connects over TLS or plaintext and sends the API key on every call.

```go
c, err := virtax.Dial(ctx, "10.0.0.10:7400", os.Getenv("VIRTAX_API_KEY"), virtax.Plaintext())
if err != nil {
	return err
}
defer c.Close()
machines, err := c.Machine.List(ctx, &machinepb.ListRequest{})
```

The client is a direct mapping of the RPCs, so the [virtax API reference](https://docs.virtax.dev/reference/api) applies as written. [`cmd/vxping`](cmd/vxping/main.go) is a minimal example.

## Repository layout

| Path | Contents |
| --- | --- |
| [`plugin/`](plugin) | The pipedv1 plugin: stages, config, unit tests and the integration test |
| [`virtax/`](virtax) | Go client, protobuf files and generated code |
| [`cmd/vxping/`](cmd/vxping) | Minimal client example |
| [`demo/paylane/`](demo/paylane) | Demo app with seven releases: v1, v2, v2.1, v2.2, v2.3, v2.4 (its `/receipts` fails on the migrated live ledger) and v2.5 (fails every 5th request) |
| [`scripts/`](scripts) | Cluster and PipeCD setup used for the end-to-end run |
| [`scripts/two-workers/`](scripts/two-workers) | Cluster file, shared storage and checks for a virtax cluster with two workers |
| [`docs/evidence.md`](docs/evidence.md) | End-to-end results, stage logs and screenshots |

## Limitations

- **No weighted traffic split.** A virtax port routes to exactly one machine, so the canary gets its own port instead of a share of the main port's traffic.
- **The error rate comes from probe requests.** With no real traffic on the canary port, `canary.errorRate` judges the requests the plugin sends to one path, plus any others that reach the port.
- **Writes to live after the copy are not carried over.** A release machine starts on a copy of live data taken when the machine is created. Writes to the live machine after that copy are lost on promote.
- **Rollback and restore bring back the state at the point.** Data written after the point was captured is not in the restored machine.
- **Kept points cost storage.** Each kept point holds frozen copies of a machine's disks and memory.
- **No rollback without a point.** If the new version holds the main port and no `VIRTAX_POINT` ran, `VIRTAX_ROLLBACK` fails and leaves the new version in place.
- **One deploy target per app.**
- **Losing a server has not been tested.** In the two-worker run, both workers were virtual machines on one physical server, and the shared storage was a single copy on the control machine.
- **A single-node cluster cannot take a second worker.** Its storage pool is a file that only its own worker reaches. Several workers need a new install on a shared pool ([virtax docs](https://docs.virtax.dev/setup/install/one-server)).

## What was built during the hackathon

Everything in this repository was written during the hackathon. The first commit is from 30 December 2026, and `git log` shows each step.

- A Go client for the virtax API, with generated code for all 21 control services
- The six-stage pipedv1 plugin, including the rehearsal on a copy of production data
- Unit tests against an in-memory virtax, plus an integration test against a real cluster
- The PayLane demo app, setup scripts, and the end-to-end run through PipeCD

The real-cluster runs found four bugs that the in-memory tests could not:

- virtax appends the image CMD to a command given without args.
- Copied disks missed writes still in the guest page cache. The plugin now runs `sync` before every capture.
- Idle machines waited out a 10 s stop grace period. They are now stopped with KILL, which takes 0.13 s.
- On virtax 0.1.30, the canary's first check often came before the app had opened its port, so a good version could fail. The plugin now waits until the app listens before it routes a port to it.

## License

[Apache License 2.0](LICENSE).

This is a community project. It is not an official PipeCD, CNCF, virtax or boxd project.
