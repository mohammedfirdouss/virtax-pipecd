# virtax plugin for PipeCD (pipedv1)

How the plugin works, stage by stage. For an overview, the results and every config field, see the [main README](../README.md).

Releases apps that run as virtax microVMs. Before the new version gets traffic, it can be rehearsed: booted from its own image against a copy of production's data, sealed off from the network. Then it is checked as a canary. Rollback starts a machine from a point captured before the release, and the last few of those points are kept so an earlier release can be brought back.

## Stages

| Stage | What it does |
| - | - |
| `VIRTAX_REHEARSE` | Captures a point of the live machine and copies the point's data disk (not its boot disk). Makes a boot disk from the new version's `image` and starts a machine from it on a new network of its own, whose net device lets nothing out (`egress: none`), with the copied data disk mounted at `data.mountAt`. The machine idles (`sleep`) instead of serving. Runs `rehearse.command` in it with `Inside/Exec`; the output goes to the stage log, and the stage fails if the command fails. With `rehearse.smoke`, it then runs a dress rehearsal on the migrated copy (below). Removes the machines, their disks, the point and the network either way. The live machine is only captured, never changed. |
| `VIRTAX_POINT` | Captures a point of the live machine and records its id in the deployment's plugin metadata (`virtax-point`). The point is labelled `pipecd-version` with the image tag the live machine runs. |
| `VIRTAX_CANARY` | Makes the new version's machine (a boot disk from `image`, plus a copy of the live machine's data disk at `data.mountAt`; an empty `data.sizeMiB` disk on the first deployment), routes the canary public port to it, and checks it every `interval` for `duration`. The checks are an HTTP GET of `httpPath` on the app's port, `command` run inside the machine, memory used from `/proc/meminfo` against `maxMemoryMiB`, and the error rate from the app's request counters against `errorRate.max` (see below). |
| `VIRTAX_PROMOTE` | Routes the main public port to the new machine (one `Port/Point` call), removes the old machine, releases the canary port, and keeps the newest rollback point of each of the newest `keepPoints` versions, this deployment's included. With no canary stage, it makes the new machine itself. |
| `VIRTAX_RESTORE` | Finds the newest kept rollback point whose `pipecd-version` is the tag in `image`, starts a machine from it, routes the main port to it, and logs how long the restore and route took. Then it removes the machine it replaced, releases the canary port, and prunes points as `VIRTAX_PROMOTE` does. If no kept point has that version, it fails before changing anything and lists the versions that are kept. See [Going back to an earlier release](#going-back-to-an-earlier-release). |
| `VIRTAX_ROLLBACK` | If the new version never took the main port, the old machine still serves, so this stage only removes the new machine. Otherwise it starts a machine from the recorded point, routes the main port to it, removes the new machine, and logs how long the restore and route took. It releases the canary port either way. |

Quick sync runs `VIRTAX_POINT`, `VIRTAX_PROMOTE`, and `VIRTAX_ROLLBACK` when auto rollback is on.

**Dress rehearsal.** With `rehearse.smoke` set, a passing command is followed by the new version serving the data it just migrated. virtax cannot restart a machine with other args, so the stage runs `sync` in the idle machine, stops and removes it (which leaves its disks), and creates a second machine from a fresh boot disk of `image`, with the app's `args`, the migrated data disk and the same sealed network. It then sends each request in `rehearse.smoke`, in order, to the app's `port` over `Inside/Tunnel`. The first request is retried until the app answers at all, since it is still starting. Each answer must have `status` (default 200) and, if set, contain `contains`; the stage fails at the first answer that does not, and logs the request, the status and the start of the body. The requests are bounded by `rehearse.timeout`, separately from the command. A copy of production data is the target, so requests that write (`POST`, `DELETE`) change only the copy.

**Waiting for the app.** virtax reports a machine as running before the app in it has opened its port. `VIRTAX_CANARY` and `VIRTAX_PROMOTE` therefore open a tunnel to `port` until something listens there, and only then route a public port to the machine. They send no request, so the app's counters do not move. The stage fails at once if the machine stops, and after 5 minutes if nothing listens.

**Several workers.** virtax chooses the worker for each new machine, and the plugin works the same wherever it lands: a point captured on one worker can start on another. A worker can hold a disk for a moment after its machine stops, and virtax refuses calls that need the disk until then. The plugin retries those calls for up to 5 minutes and logs which worker it is waiting for. A cleanup removes everything else first, so one held disk leaves nothing else behind. Stage logs name the worker of each machine.

**No weighted canary.** A virtax public port routes to exactly one machine, so traffic cannot be split by weight. The canary gets its own public port (labelled `pipecd-port=canary`) next to the main one (`pipecd-port=main`).

**Error rate.** The canary port gets no share of the main port's traffic, so an error rate needs requests from somewhere. `canary.errorRate` works like this:

1. The app counts its requests and its failed requests in two counters and serves them in the Prometheus text format on `metricsPath`. Each counter's series are summed, whatever their labels.
2. When the canary starts, the plugin reads both counters once, before any check.
3. On every check it first sends `probeRequests` GETs to `probePath` (if set) through `Inside/Tunnel`, then reads the counters again. The error rate is the increase in failed requests divided by the increase in requests since the start.
4. The canary fails as soon as at least `minRequests` requests have come in and the rate is over `max`. On the last check it also fails if fewer than `minRequests` came in, because a rate over a handful of requests decides nothing.
5. It fails if a counter goes down (the app restarted), if failed requests outnumber requests, or if the metrics page is missing, does not answer 2xx, lacks either counter, or has a malformed sample of either.

The probe answers are logged but do not decide: the counters do, so requests from anyone else who reaches the canary port count as well. The limits: the probe exercises one GET path, not the mix real users send, so it catches a version that fails broadly but can miss one that fails only on rare requests. The window is the whole canary, so with the default duration and interval (a check every 5s for 1m, 10 probes each) a 5% limit is judged over about 120 requests. The app must count requests itself and expose both counters from the start, at 0; a counter that only appears after its first increment fails the first reading.

**Piped needs only the control API.** The HTTP check goes over `Inside/Tunnel` and the other checks over `Inside/Exec`, so piped needs no route to the machines or to the public ports. The memory check and the rehearsal's wait for its data mount read `/proc` with `cat`, and the rehearsal idles with `sleep`, so the image needs both (busybox or any distro base has them).

**State lives on a data disk.** The app keeps its state under `data.mountAt`, on a disk apart from the boot disk, so a new version can boot from its own image and still get live state. Each release machine starts on a copy of live's data disk taken when it is made; writes to live after that copy are not carried over on promote. The app migrates its data on start. A live machine made before data disks has nothing to copy, so rehearse and canary fail on it rather than start the new version on empty data.

**The live machine is whatever the main port routes to.** The plugin reads that from virtax, not from PipeCD metadata. That makes it the same fact users see, so it cannot drift from reality across deployments.

Each stage can be run again and lands in the same state. Machines, disks and points are found by their labels (`pipecd-app`, `pipecd-deployment`, `pipecd-purpose`) before anything new is made. Release machines and rollback points also carry `pipecd-version`, the image tag. A live machine made before that label takes its version from the running deployment's `image`.

## Going back to an earlier release

`VIRTAX_ROLLBACK` only undoes the deployment it runs in. To go back further, commit an app config that names the earlier version in `image` and runs `VIRTAX_POINT` then `VIRTAX_RESTORE`:

```yaml
spec:
  pipeline:
    stages:
      - name: VIRTAX_POINT
      - name: VIRTAX_RESTORE
  plugins:
    virtax:
      image: ghcr.io/example/notes:v1   # the release to go back to
```

PipeCD deploys that commit like any other. `VIRTAX_POINT` captures the current live machine, so a failed restore rolls back to it. `VIRTAX_RESTORE` starts the newest kept point labelled `pipecd-version=v1` and moves the main port to it. Put the release pipeline back in the next commit.

The target comes from `image` and not from a stage option, so that Git says which version runs and PipeCD shows that tag as the deployed version. PipeCD v1 starts a deployment from what a commit's app config says; the plugin gets no other input.

**What comes back.** The machine as it was when the point was captured, its data disk included. Data written after that point is not in it. To run an old image on current data instead, change only `image` and keep the release pipeline.

**Which versions can come back.** Each `VIRTAX_POINT` captures the version that was live before its release. Retention counts versions, not points: a failed release also captures a point, and only the newest point of each version is kept. With `keepPoints: 3`, the three newest versions that were live before a release can be restored. Each kept point holds frozen copies of the machine's disks and its memory, so storage grows with `keepPoints`.

## Config

Piped config:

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
            address: 10.0.0.10:7400   # or api.example.com:443
            plaintext: true           # inside the cluster network
            apiKeyEnv: VIRTAX_API_KEY # env var with the key from `vx key create`
            # caFile: /path/.virtax-state/ca.pem
            network: web              # name (made if missing) or net_... id
            # portRange: public       # default: first range for ports
            # registryCredential: rgc_...  # from `vx registry-credential create`, for private registries
```

Application config (`app.pipecd.yaml`):

```yaml
apiVersion: pipecd.dev/v1beta1
kind: Application
spec:
  name: notes
  pipeline:
    stages:
      - name: VIRTAX_REHEARSE
      - name: VIRTAX_POINT
      - name: VIRTAX_CANARY
      - name: VIRTAX_PROMOTE
  plugins:
    virtax:
      name: notes
      image: ghcr.io/example/notes:v2
      port: 8080
      cpus: 1
      memoryMiB: 512
      args: ["notes", "serve"]
      keepPoints: 3               # versions that keep a rollback point, for VIRTAX_ROLLBACK and VIRTAX_RESTORE
      data:
        mountAt: /var/lib/notes   # where the app keeps its state
        sizeMiB: 1024             # the first deployment's empty data disk
      rehearse:
        command: ["notes", "migrate"]  # the new version, on a copy of live data
        timeout: 2m
        smoke:                         # then the new version serving that copy
          - path: /healthz             # method GET, status 200 by default
          - path: /notes
            contains: "notes"          # the body must contain this
          - method: POST
            path: /notes?text=hello
            status: 201
      canary:
        httpPath: /healthz
        duration: 1m
        interval: 5s
        maxMemoryMiB: 400
        errorRate:
          max: 0.05                 # fail above 5% failed requests; required
          probePath: /              # GET this on every check, so the canary gets requests
          # probeRequests: 10       # per check
          # minRequests: 20         # fewer than this by the end fails the canary
          # metricsPath: /metrics
          # requestsMetric: http_requests_total
          # errorsMetric: http_errors_total
```

The rehearse command runs in the new version: its binaries, its image, booted fresh. Its data is a copy of live's data disk taken a moment before, so `notes migrate` runs the new code against production's real data, and nothing can leave the machine.

## Build and test

```sh
go build -o virtax-plugin ./plugin
go test ./plugin/
```

The tests run every stage against an in-memory virtax served over gRPC, through the generated clients.

`plugin/real_test.go` runs the demo's v1, v2, v2.1, v2.2 and v2.4 releases against a real cluster (build tag `integration`; see the file for the variables). `docs/evidence/integration-run.log` is one run.

`plugin/real2w_test.go` makes a release and a rollback cross between two workers of a real cluster. It needs `VIRTAX_WORKERS` as well.
