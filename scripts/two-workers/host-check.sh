#!/bin/bash
# Checks that a host can run its part of the two-worker cluster. Changes nothing.
#
#   ssh vx2-w0.boxd 'bash -s worker' < scripts/two-workers/host-check.sh
#   ssh vx2-ctl.boxd 'bash -s control' < scripts/two-workers/host-check.sh
#
# The limits are those of virtax-install 0.1.30 unless a line says otherwise.
set -u
role=${1:-}
case $role in control | worker) ;; *) echo "usage: host-check.sh control|worker" >&2; exit 2 ;; esac

failed=0
ok() { echo "ok    $*"; }
warn() { echo "warn  $*"; }
fail() { echo "FAIL  $*"; failed=1; }
at_least() { [ "$(printf '%s\n' "$1" "$2" | sort -V | head -n 1)" = "$1" ]; }
apt_has() { apt-cache policy "$1" 2>/dev/null | grep -q 'Candidate: [^(]'; }

if sudo -n true 2>/dev/null; then ok "sudo without a password"; else fail "sudo asks for a password"; fi

kernel=$(uname -r)
echo "      host $(hostname), $(uname -m), kernel $kernel"

# The kernel's settings: from its headers, else from /boot, as virtax-install reads them.
headers=/lib/modules/$kernel/build/include/config/auto.conf
config=$headers
[ -f "$config" ] || config=/boot/config-$kernel
setting() { sed -n "s/^CONFIG_$1=//p" "$config"; }

has_driver() { [ "$(setting "$2")" = y ] || PATH=$PATH:/sbin:/usr/sbin modinfo -k "$kernel" "$1" >/dev/null 2>&1; }

drivers="geneve:GENEVE dummy:DUMMY"
built_in="BPF_SYSCALL NET_XGRESS"
if [ "$role" = worker ]; then
  drivers="$drivers tun:TUN vhost_net:VHOST_NET nf_conntrack_netlink:NF_CT_NETLINK nf_tables:NF_TABLES nft_chain_nat:NFT_NAT nft_masq:NFT_MASQ"
  built_in="$built_in NF_TABLES_IPV4 MAPPING_DIRTY_HELPERS"
fi
if [ -f "$config" ]; then
  for driver in $drivers; do
    if has_driver "${driver%%:*}" "${driver##*:}"; then ok "driver ${driver%%:*}"; else fail "the kernel has no ${driver%%:*} driver"; fi
  done
  for symbol in $built_in; do
    if [ "$(setting "$symbol")" = y ]; then ok "kernel built with $symbol"; else fail "the kernel is built without $symbol"; fi
  done
elif [ "$role" = control ]; then
  warn "no kernel configuration to read: install linux-headers-$kernel to check the ingress's drivers"
else
  fail "the kernel's configuration is in neither $headers nor $config: install linux-headers-$kernel"
fi

if [ "$role" = worker ]; then
  if at_least 6.17 "${kernel%%-*}"; then ok "kernel 6.17 or later"; else fail "kernel $kernel is older than 6.17"; fi
  if [ -c /dev/kvm ]; then ok "/dev/kvm"; else fail "/dev/kvm is missing"; fi

  # The host module is built here by DKMS. `up` installs what apt has.
  if [ -f "$headers" ]; then ok "kernel headers"
  elif apt_has "linux-headers-$kernel"; then ok "apt has linux-headers-$kernel"
  else fail "no headers for $kernel, here or in apt (run apt-get update first)"; fi

  dkms=$(dpkg-query -W -f '${Version}' dkms 2>/dev/null)
  [ -n "$dkms" ] || dkms=$(apt-cache policy dkms 2>/dev/null | sed -n 's/^ *Candidate: //p')
  if [ -n "$dkms" ] && dpkg --compare-versions "$dkms" ge 3.0.11 2>/dev/null; then ok "dkms $dkms"
  else fail "dkms 3.0.11 or later is neither installed nor in apt (found: ${dkms:-none})"; fi

  if [ -f "$config" ]; then
    gcc_version=$(setting GCC_VERSION)
    major=$((${gcc_version:-0} / 10000))
    if [ "$major" -eq 0 ]; then fail "the kernel was not built by gcc"
    elif [ "$(gcc -dumpversion 2>/dev/null | cut -d. -f1)" = "$major" ] || command -v "gcc-$major" >/dev/null 2>&1; then ok "gcc $major, which built the kernel"
    elif apt_has "gcc-$major"; then ok "apt has gcc-$major, which built the kernel"
    else fail "gcc $major, which built the kernel, is neither here nor in apt"; fi
  fi

  if [ "$(cat /proc/sys/net/ipv4/conf/all/rp_filter)" = 1 ]; then
    fail "net.ipv4.conf.all.rp_filter is 1: machines would reach nothing outside; set it to 2"
  else ok "rp_filter is not strict"; fi
fi

# A worker keeps 20 GiB, or 2% of the file system when that is more, free.
read -r total free <<<"$(df -Pk /var/lib | awk 'NR == 2 { print int($2 / 1048576), int($4 / 1048576) }')"
keep=$((total / 50 > 20 ? total / 50 : 20))
if [ "$role" = worker ]; then
  if [ "$free" -gt "$keep" ]; then ok "$free GiB free on /var/lib; virtax keeps $keep of it free"
  else fail "$free GiB free on /var/lib; virtax keeps $keep free, so machines could not write"; fi
elif [ "$free" -ge 40 ]; then ok "$free GiB free on /var/lib"
else warn "$free GiB free on /var/lib; under 40 (our own figure) is little for the pool and the registry"; fi

card=$(ip -4 route show default | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }')
if [ -n "$card" ]; then
  addresses=$(ip -4 -o addr show dev "$card" | awk '{ print $4 }' | tr '\n' ' ')
  ok "default route by card $card, addresses: $addresses"
  mtu=$(cat "/sys/class/net/$card/mtu")
  if [ "$mtu" -ge 1500 ]; then ok "MTU $mtu"; else fail "MTU $mtu on $card: the tunnel between workers needs 1500"; fi
  for address in $addresses; do
    second=${address#*.}
    second=${second%%.*}
    if [ "${address%%.*}" = 10 ] && [ "$second" -ge 64 ] && [ "$second" -le 127 ]; then
      fail "$address is in 10.64.0.0/10, the machines' block: set [cluster] addresses to another"
    fi
  done
else
  fail "no default route"
fi
exit $failed
