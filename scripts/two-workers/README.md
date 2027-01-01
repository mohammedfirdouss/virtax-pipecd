# Two-worker cluster

Files for a new virtax 0.1.30 cluster on three hosts: `vx2-ctl` (control node, ingress node, pool store) and the workers `vx2-w0` and `vx2-w1`. A single-node cluster can't grow into this one.

`vx2-ctl` needs **two private addresses** on its card. Every virtax node takes TCP 7401 and 7402 at its own address, so the control node and the ingress node can't share one. The dry run accepts a file with one address; `up` then refuses it before it changes a host.

1. Check each host: `ssh vx2-w0.boxd 'bash -s worker' < host-check.sh`, the same for `vx2-w1`, and `bash -s control` for `vx2-ctl`.
2. Add the second address on `vx2-ctl`, with the prefix length of the first: `sudo ip addr add INGRESS_IP/PREFIX dev CARD`. It is gone after a reboot.
3. On each worker, make the name `BUCKET.POOL_HOST` resolve to the pool store, and install its CA: copy it to `/usr/local/share/ca-certificates/vx2-pool.crt` and run `sudo update-ca-certificates`. The store's certificate must name `BUCKET.POOL_HOST`.
4. Check the network: `CTL_IP=... INGRESS_IP=... W0_IP=... W1_IP=... POOL_URL=https://BUCKET.POOL_HOST:PORT/ ./network-check.sh`. No line may say `FAIL`. The hosts need `python3`.
5. In a new directory outside git, which you keep, run `umask 077`, copy `cluster.toml.tmpl` there as `cluster.toml` and fill it in. `grep '^[^#]*@[A-Z0-9_]*@' cluster.toml` must print nothing.
6. With `virtax-install` 0.1.30, run `./virtax-install up cluster.toml --dry-run`, then `./virtax-install up cluster.toml`. The cluster's keys are in `.virtax-state` beside the file.

If the workers can't reach the second address, give the ingress node a fourth host: set its `ssh` and `at` to that host, and the range's `blocks` and the ingress's `addresses` to that host's address. The dry run accepts this form; it has not been run.
