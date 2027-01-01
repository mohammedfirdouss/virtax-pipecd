#!/bin/bash
# Installs and starts the pool store of the two-worker cluster: versitygw 1.12.0,
# one S3-compatible server that keeps the bucket as files on this host's disk.
# Run it as root on vx2-ctl (x86-64, systemd), before `virtax-install up`:
#
#   ssh vx2-ctl.boxd 'sudo CTL_IP=10.0.0.10 bash -s' < scripts/two-workers/store-up.sh
#
# It serves the bucket `pool` at https://store.vx2.internal:9443, on CTL_IP only.
# Its files are in /etc/vx2-pool: ca.crt, which each worker must trust, and
# store.env, which holds the bucket's key. The key is made here, is readable by
# root alone and is never printed. Safe to run again: it keeps the key, the
# certificate and the data. To start over, stop vx2-pool and remove
# /etc/vx2-pool and /var/lib/vx2-pool.
set -euo pipefail

main() {
  local ip=${CTL_IP:?set CTL_IP to the address of this host that the workers reach}
  local host=store.vx2.internal port=9443 bucket=pool region=us-east-1 # as in cluster.toml.tmpl
  local etc=/etc/vx2-pool data=/var/lib/vx2-pool user=vx2-pool
  local name=versitygw_v1.12.0_Linux_x86_64
  local sum=15b44981a0e50e3c96eaa44c416b396a12122fe3f625e71f2db1c26cf36d508e
  [ "$(id -u)" = 0 ] || { echo "run this as root" >&2; exit 1; }

  umask 077
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  cd "$tmp"

  if ! /usr/local/bin/versitygw --version 2>/dev/null | grep -q '1\.12\.0'; then
    curl -fsSLO "https://github.com/versity/versitygw/releases/download/v1.12.0/$name.tar.gz"
    echo "$sum  $name.tar.gz" | sha256sum -c --quiet
    tar xzf "$name.tar.gz"
    install -m 755 "$name/versitygw" /usr/local/bin/versitygw
  fi

  id "$user" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$user"
  install -d -m 750 -g "$user" "$etc"
  install -d -m 700 -o "$user" -g "$user" "$data"

  if [ ! -s "$etc/store.env" ]; then
    printf 'ROOT_ACCESS_KEY_ID=%s\nROOT_SECRET_ACCESS_KEY=%s\n' \
      "$(openssl rand -hex 10)" "$(openssl rand -hex 32)" >store.env
    install -m 600 store.env "$etc/store.env"
  fi

  # A CA of its own, whose key is thrown away once it has signed the store's
  # certificate. virtax connects to pool.store.vx2.internal, so that name is in it.
  if [ ! -s "$etc/store.crt" ]; then
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 \
      -keyout ca.key -out ca.crt -subj "/CN=vx2 pool CA" \
      -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
      -keyout store.key -out store.csr -subj "/CN=$host" 2>/dev/null
    printf '%s\n' 'basicConstraints=critical,CA:FALSE' 'keyUsage=critical,digitalSignature' \
      'extendedKeyUsage=serverAuth' "subjectAltName=DNS:$host,DNS:$bucket.$host" >store.ext
    openssl x509 -req -in store.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 30 -sha256 \
      -extfile store.ext -out store.crt 2>/dev/null
    install -m 640 -g "$user" store.key "$etc/store.key"
    install -m 644 ca.crt "$etc/ca.crt"
    install -m 644 store.crt "$etc/store.crt"
  fi
  openssl verify -CAfile "$etc/ca.crt" -purpose sslserver -verify_hostname "$bucket.$host" "$etc/store.crt" >/dev/null

  cat >/etc/systemd/system/vx2-pool.service <<UNIT
[Unit]
Description=Pool store of the two-worker virtax cluster (versitygw)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0
[Service]
User=$user
EnvironmentFile=$etc/store.env
ExecStart=/usr/local/bin/versitygw --port $ip:$port --cert $etc/store.crt --key $etc/store.key --region $region --virtual-domain $host:$port --keep-alive --quiet posix --fsync $data
Restart=always
RestartSec=2
LimitNOFILE=65536
[Install]
WantedBy=multi-user.target
UNIT
  chmod 644 /etc/systemd/system/vx2-pool.service
  systemctl daemon-reload
  systemctl enable --quiet vx2-pool
  systemctl restart vx2-pool

  # ask METHOD HOST PATH: prints the status. curl reads the key from a file, not its arguments.
  # shellcheck source=/dev/null
  (. "$etc/store.env" && printf 'user = "%s:%s"\n' "$ROOT_ACCESS_KEY_ID" "$ROOT_SECRET_ACCESS_KEY") >curlrc
  ask() {
    curl -sS -m 10 -o /dev/null -w '%{http_code}' -K curlrc --aws-sigv4 "aws:amz:$region:s3" \
      --cacert "$etc/ca.crt" --resolve "$2:$port:$ip" -X "$1" "https://$2:$port$3"
  }
  local said=000
  for _ in $(seq 1 30); do
    said=$(ask PUT "$host" "/$bucket" 2>curl.err) && break
    sleep 1
  done
  case $said in
    200 | 409) ;; # made now, or there already
    *) echo "the store did not make the bucket (HTTP $said): $(cat curl.err)" >&2; exit 1 ;;
  esac
  said=$(ask GET "$bucket.$host" '/?list-type=2')
  [ "$said" = 200 ] || { echo "the store does not list the bucket (HTTP $said)" >&2; exit 1; }

  echo "ok    https://$bucket.$host:$port serves the bucket, on $ip"
  echo "      each worker needs $etc/ca.crt and, in /etc/hosts: $ip $host $bucket.$host"
}
main </dev/null # the script may itself come from standard input
