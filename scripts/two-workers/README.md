# Two-worker cluster

Files for a new virtax 0.1.30 cluster on three hosts: `vx2-ctl` (control node, ingress node, pool store) and the workers `vx2-w0` and `vx2-w1`. A single-node cluster can't grow into this one.

`vx2-ctl` needs **two private addresses** on its card. Every virtax node takes TCP 7401 and 7402 at its own address, so the control node and the ingress node can't share one. The dry run accepts a file with one address; `up` then refuses it before it changes a host.

1. Check each host: `ssh vx2-w0.boxd 'bash -s worker' < host-check.sh`, the same for `vx2-w1`, and `bash -s control` for `vx2-ctl`.
2. Add the second address on `vx2-ctl`, with the prefix length of the first: `sudo ip addr add INGRESS_IP/PREFIX dev CARD`. It is gone after a reboot.
3. Check the network: `CTL_IP=... INGRESS_IP=... W0_IP=... W1_IP=... ./network-check.sh`. No line may say `FAIL`. The hosts need `python3`.
4. Start the pool store: `ssh vx2-ctl.boxd 'sudo CTL_IP=... bash -s' < store-up.sh`. It makes the bucket's key and the store's certificate on `vx2-ctl`.
5. On each worker, save `/etc/vx2-pool/ca.crt` of `vx2-ctl` as `/usr/local/share/ca-certificates/vx2-pool.crt`, run `sudo update-ca-certificates`, and add `CTL_IP store.vx2.internal pool.store.vx2.internal` to `/etc/hosts`. Run step 3 again with `POOL_URL=https://pool.store.vx2.internal:9443/`.
6. In a new directory outside git, which you keep, run `umask 077`, copy `cluster.toml.tmpl` there as `cluster.toml` and fill it in. The bucket's key is in `/etc/vx2-pool/store.env` on `vx2-ctl`. `grep '^[^#]*@[A-Z0-9_]*@' cluster.toml` must print nothing.
7. With `virtax-install` 0.1.30, run `./virtax-install up cluster.toml --dry-run`, then `./virtax-install up cluster.toml`. The cluster's keys are in `.virtax-state` beside the file.

The pool store is [versitygw](https://github.com/versity/versitygw) 1.12.0. virtax refuses a bucket whose store ignores `If-Match` on a delete, as MinIO does. It is one copy on one host: if `vx2-ctl` is down, so is the pool. virtax logs that such a store is served "at its operator's own risk".

If the workers can't reach the second address, give the ingress node a fourth host: set its `ssh` and `at` to that host, and the range's `blocks` and the ingress's `addresses` to that host's address. The dry run accepts this form; it has not been run.
