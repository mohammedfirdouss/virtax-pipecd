#!/bin/bash
# Checks the network between the three hosts, from your computer, over ssh.
# Run it before `virtax-install up`: virtax takes UDP 6082 itself. It starts
# listeners on the hosts for at most two minutes and leaves nothing behind.
#
#   CTL_IP=... INGRESS_IP=... W0_IP=... W1_IP=... scripts/two-workers/network-check.sh
#
# CTL_SSH, W0_SSH and W1_SSH default to vx2-ctl.boxd, vx2-w0.boxd and
# vx2-w1.boxd. CTL_PORTS are other TCP ports of vx2-ctl the workers use (the
# registry's 5000 unless given). With POOL_URL=https://BUCKET.HOST:PORT/ each
# worker also asks the running pool store, which proves its name and CA there.
set -eu
: "${CTL_IP:?}" "${INGRESS_IP:?}" "${W0_IP:?}" "${W1_IP:?}"
CTL_SSH=${CTL_SSH:-vx2-ctl.boxd} W0_SSH=${W0_SSH:-vx2-w0.boxd} W1_SSH=${W1_SSH:-vx2-w1.boxd}
CTL_PORTS=${CTL_PORTS-5000}

# On a host: `serve IP:tcp|udp:PORT...` listens; `probe KIND:FROM:TO:PORT...` tries each.
IFS= read -r -d '' program <<'PYTHON' || true
import errno, select, socket, subprocess, sys, time
mode, specs = sys.argv[1], sys.argv[2:]
FULL = b"v" * 1472  # with its headers, a whole 1500-byte packet

def udp(address, port):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.IPPROTO_IP, 10, 2)  # IP_MTU_DISCOVER, IP_PMTUDISC_DO: never fragment
    s.bind((address, port))
    return s

def serve():
    tcps, udps = [], []
    for spec in specs:
        address, kind, port = spec.split(":")
        try:
            if kind == "udp":
                udps.append(udp(address, int(port)))
            else:
                s = socket.socket()
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                s.bind((address, int(port)))
                s.listen(16)
                tcps.append(s)
        except OSError as error:
            # Another program's TCP listener proves the path just as well.
            if kind == "udp" or error.errno != errno.EADDRINUSE:
                print("cannot listen on %s: %s" % (spec, error), flush=True)
                return
    print("ready", flush=True)
    end = time.time() + 120
    while time.time() < end:
        for s in select.select([sys.stdin] + tcps + udps, [], [], 1)[0]:
            if s is sys.stdin:
                return  # the caller is gone
            if s in tcps:
                s.accept()[0].close()
            else:
                data, peer = s.recvfrom(2048)
                s.sendto(data, peer)

def probe(kind, source, to, port):
    if kind == "ping":
        done = subprocess.run(["ping", "-M", "do", "-s", "1472", "-c", "3", "-W", "2", "-I", source, to], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        if done.returncode:
            raise OSError("no answer to a 1472-byte ping that may not be fragmented")
    elif kind == "tcp":
        socket.create_connection((to, int(port)), 3, (source, 0)).close()
    else:
        s = udp(source, 0)
        s.settimeout(1)
        for _ in range(3):
            s.sendto(FULL, (to, int(port)))
            try:
                if s.recvfrom(2048)[0] == FULL:
                    return
            except socket.timeout:
                pass
        raise OSError("no answer to a full-size datagram")

if mode == "serve":
    serve()
else:
    for spec in specs:
        try:
            probe(*spec.split(":"))
            print("ok   ", spec, flush=True)
        except OSError as error:
            print("FAIL ", spec, error, flush=True)
PYTHON
program=$(base64 <<<"$program" | tr -d '\n')
on() { # HOST MODE SPEC...
  local host=$1
  shift
  # shellcheck disable=SC2029 # $program and the specs are meant to expand here
  ssh -o BatchMode=yes -o ConnectTimeout=10 "$host" "python3 -c \"import base64; exec(base64.b64decode('$program'))\" $*"
}

tmp=$(mktemp -d)
mkfifo "$tmp/open"
exec 9<>"$tmp/open" # the listeners stop when this closes
trap 'exec 9>&-; wait; rm -rf "$tmp"' EXIT

serve() { # NAME HOST SPEC...
  local name=$1 host=$2
  shift 2
  on "$host" serve "$@" <"$tmp/open" >"$tmp/$name" 2>&1 9>&- &
}
ctl_listens="$CTL_IP:tcp:7401 $INGRESS_IP:udp:6082"
from_w0="tcp:$W0_IP:$CTL_IP:7401" from_w1="tcp:$W1_IP:$CTL_IP:7401"
for port in $CTL_PORTS; do
  ctl_listens="$ctl_listens $CTL_IP:tcp:$port"
  from_w0="$from_w0 tcp:$W0_IP:$CTL_IP:$port" from_w1="$from_w1 tcp:$W1_IP:$CTL_IP:$port"
done
# shellcheck disable=SC2086 # the lists are split on purpose, here and below
serve ctl "$CTL_SSH" $ctl_listens
serve w0 "$W0_SSH" "$W0_IP:tcp:7402" "$W0_IP:tcp:7403" "$W0_IP:udp:6082"
serve w1 "$W1_SSH" "$W1_IP:tcp:7402" "$W1_IP:tcp:7403" "$W1_IP:udp:6082"
for name in ctl w0 w1; do
  for _ in $(seq 1 30); do [ -s "$tmp/$name" ] && break; sleep 1; done
  grep -q '^ready$' "$tmp/$name" || { echo "FAIL  listeners on $name: $(cat "$tmp/$name")"; exit 1; }
done

# 7401 control node, 7402 replication to each node, 7403 worker, UDP 6082 Geneve.
from_ctl=""
for worker in "$W0_IP" "$W1_IP"; do
  from_ctl="$from_ctl ping:$CTL_IP:$worker:- tcp:$CTL_IP:$worker:7402 tcp:$CTL_IP:$worker:7403"
  from_ctl="$from_ctl ping:$INGRESS_IP:$worker:- tcp:$INGRESS_IP:$worker:7403 udp:$INGRESS_IP:$worker:6082"
done
from_w0="$from_w0 ping:$W0_IP:$CTL_IP:- ping:$W0_IP:$INGRESS_IP:- udp:$W0_IP:$INGRESS_IP:6082"
from_w0="$from_w0 ping:$W0_IP:$W1_IP:- tcp:$W0_IP:$W1_IP:7403 udp:$W0_IP:$W1_IP:6082"
from_w1="$from_w1 ping:$W1_IP:$CTL_IP:- ping:$W1_IP:$INGRESS_IP:- udp:$W1_IP:$INGRESS_IP:6082"
from_w1="$from_w1 ping:$W1_IP:$W0_IP:- tcp:$W1_IP:$W0_IP:7403 udp:$W1_IP:$W0_IP:6082"

failed=0
try() { # HOST SPEC...
  local host=$1 said
  shift
  said=$(on "$host" probe "$@" </dev/null) || said="$said
FAIL  the probes on $host did not run to the end"
  echo "$said"
  [ "$(grep -c '^ok ' <<<"$said")" -eq $# ] || failed=1
}
echo "      kind:from:to:port"
# shellcheck disable=SC2086
{ try "$CTL_SSH" $from_ctl; try "$W0_SSH" $from_w0; try "$W1_SSH" $from_w1; }

if [ -n "${POOL_URL:-}" ]; then
  for host in "$W0_SSH" "$W1_SSH"; do
    # Any HTTP answer will do; a name or a certificate that fails gives none.
    # shellcheck disable=SC2029
    if said=$(ssh -o BatchMode=yes "$host" "curl -sS -m 10 -o /dev/null -w '%{http_code}' '$POOL_URL' 2>&1" </dev/null); then echo "ok    $host reaches $POOL_URL (HTTP $said)"
    else echo "FAIL  $host: $said"; failed=1; fi
  done
else
  echo "skip  the pool store: POOL_URL is not set"
fi
exit $failed
