# Two-worker cluster

Files for a new virtax 0.1.30 cluster on three hosts: `vx2-ctl` (control node, ingress node, pool store) and the workers `vx2-w0` and `vx2-w1`. A single-node cluster can't grow into this one.

A cluster with this layout ran on 1 Jan 2027, with the three hosts as virtual machines on one physical host: [the run](../../docs/evidence.md#fourth-run-two-workers). Its pool `size` was 512 GiB; the template has 256.

`vx2-ctl` needs **three private addresses** on its card:

| Address | Used by |
| --- | --- |
| `CTL_IP` | The control node, the pool store and the image registry |
| `INGRESS_IP` | The ingress node. Every virtax node takes TCP 7401 and 7402 at its own address, so it can't share `CTL_IP`. The dry run accepts a file where they share one; `up` then refuses it before it changes a host. |
| `PORTS_IP` | The apps' public ports. virtax lets no machine reach a node's own address, so with the ports on `CTL_IP` a machine can't reach an app through its public port. Clients outside the cluster can, which hides the fault. |

The commands below use the SSH names of our hosts (`vx2-ctl.boxd`, `vx2-w0.boxd`, `vx2-w1.boxd`). Use your own in their place. Run them from this directory.

1. Check each host: `ssh vx2-w0.boxd 'bash -s worker' < host-check.sh`, the same for `vx2-w1`, and `bash -s control` for `vx2-ctl`.
2. Add the other two addresses on `vx2-ctl`, with the prefix length of the first: `sudo ip addr add INGRESS_IP/PREFIX dev CARD`, and the same for `PORTS_IP`. To keep them after a reboot, put them in the host's netplan files instead.
3. Check the network: `CTL_IP=... INGRESS_IP=... W0_IP=... W1_IP=... ./network-check.sh`. No line may say `FAIL`. The hosts need `python3`. It does not check `PORTS_IP`.
4. Start the pool store: `ssh vx2-ctl.boxd 'sudo CTL_IP=... bash -s' < store-up.sh`. It makes the bucket's key and the store's certificate on `vx2-ctl`.
5. On each worker, save `/etc/vx2-pool/ca.crt` of `vx2-ctl` as `/usr/local/share/ca-certificates/vx2-pool.crt`, run `sudo update-ca-certificates`, and add `CTL_IP store.vx2.internal pool.store.vx2.internal` to `/etc/hosts`. Run step 3 again with `POOL_URL=https://pool.store.vx2.internal:9443/`.
6. In a new directory outside git, which you keep, run `umask 077`, copy `cluster.toml.tmpl` there as `cluster.toml` and fill it in. The bucket's key is in `/etc/vx2-pool/store.env` on `vx2-ctl`. `grep '^[^#]*@[A-Z0-9_]*@' cluster.toml` must print nothing.
7. With `virtax-install` 0.1.30, run `./virtax-install up cluster.toml --dry-run`, then `./virtax-install up cluster.toml`. To change the file later, run `up` again: it drains and restarts the workers one at a time. The cluster's keys are in `.virtax-state` beside the file.

The pool store is [versitygw](https://github.com/versity/versitygw) 1.12.0. virtax refuses a bucket whose store ignores `If-Match` on a delete, as MinIO does. It is one copy on one host: if `vx2-ctl` is down, so is the pool. virtax logs that such a store is served "at its operator's own risk".

If the workers can't reach `INGRESS_IP`, give the ingress node a fourth host with two addresses: set its `ssh` and `at` to that host and its first address, and use the second as `PORTS_IP`. The dry run accepts this form; it has not been run.
