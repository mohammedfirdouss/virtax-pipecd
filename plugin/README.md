# virtax plugin for PipeCD (pipedv1)

Releases apps that run as virtax microVMs. Before the new version gets traffic, it can be rehearsed against a fork of production and checked as a canary. Rollback starts a machine from a point captured before the release.

## Stages

| Stage | What it does |
| - | - |
| `VIRTAX_REHEARSE` | Captures a point of the live machine and forks it (copies the point's disks, then starts a machine from the point) onto a new network. The fork's net device lets nothing out. Runs `rehearse.command` in the fork with `Inside/Exec` and puts its output in the stage log. Fails if the command fails. Removes the fork, its disks, point and network either way. |
| `VIRTAX_POINT` | Captures a point of the live machine and records its id in the deployment's plugin metadata (`virtax-point`). |
| `VIRTAX_CANARY` | Makes the new version's machine (a disk from `image`), routes the canary public port to it, and checks it every `interval` for `duration`. The checks are an HTTP GET of `httpPath` through the canary port, `command` run inside the machine, and memory used from `/proc/meminfo` against `maxMemoryMiB`. |
| `VIRTAX_PROMOTE` | Routes the main public port to the new machine (one `Port/Point` call) and removes the old machine. With no canary stage, it makes the new machine itself. |
| `VIRTAX_ROLLBACK` | If the new version never took the main port, the old machine still serves, so this stage only removes the new machine. Otherwise it starts a machine from the recorded point, routes the main port to it, removes the new machine, and logs how long the restore and route took. |

Quick sync runs `VIRTAX_POINT`, `VIRTAX_PROMOTE`, and `VIRTAX_ROLLBACK` when auto rollback is on.

**No weighted canary.** A virtax public port routes to exactly one machine, so traffic cannot be split by weight. The canary gets its own public port (labelled `pipecd-port=canary`) next to the main one (`pipecd-port=main`).

**The live machine is whatever the main port routes to.** The plugin reads that from virtax, not from PipeCD metadata. That makes it the same fact users see, so it cannot drift from reality across deployments.

Each stage can be run again and lands in the same state. Machines, disks and points are found by their labels (`pipecd-app`, `pipecd-deployment`, `pipecd-purpose`) before anything new is made.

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
      rehearse:
        command: ["notes", "migrate", "--check"]
        timeout: 2m
      canary:
        httpPath: /healthz
        duration: 1m
        interval: 5s
        maxMemoryMiB: 400
```

The rehearse command runs inside the fork, so it runs on the live version's filesystem with live memory and disk state. Put the command in the image that is live when the rehearsal runs.

## Build and test

```sh
go build -o virtax-plugin ./plugin
go test ./plugin/
```

The tests run every stage against an in-memory virtax served over gRPC, through the generated clients.
