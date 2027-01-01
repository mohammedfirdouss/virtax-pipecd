#!/bin/sh
# Prepares a virtax cluster for the demo. Run on the cluster's host (its control
# host, if it has several), from a checkout of this repo, with vx and jq on PATH
# and Docker installed.
#
#   ADDR=10.33.143.191 scripts/cluster-setup.sh
#
# It starts a private registry (password protected, on ADDR:5000), saves its
# sign-in in virtax, and pushes the PayLane releases to it. virtax fetches
# images from a private address only with saved credentials. It prints the
# credential id for the piped config's `registryCredential`.
#
# VIRTAX_STATE: directory holding the cluster's `api-key` file, if it is not
# ~/virtax-cluster/.virtax-state. Not read when VIRTAX_API_KEY is set.
set -eu
ADDR=${ADDR:?set ADDR to the host address virtax listens on}
VIRTAX_STATE=${VIRTAX_STATE:-$HOME/virtax-cluster/.virtax-state}
VIRTAX_API_KEY=${VIRTAX_API_KEY:-$(cat "$VIRTAX_STATE/api-key")}
export VIRTAX_API="$ADDR" VIRTAX_API_KEY
cd "$(dirname "$0")/.."

# Docker's FORWARD policy drops the machines' traffic. These rules are lost on
# reboot, so this script can be run again.
for rule in "-s 10.64.0.0/10 -j ACCEPT" "-d 10.64.0.0/10 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT"; do
  # shellcheck disable=SC2086
  sudo iptables -C DOCKER-USER $rule 2>/dev/null || sudo iptables -I DOCKER-USER $rule
done

mkdir -p ~/registry
[ -s ~/registry/password ] || (umask 077; head -c 18 /dev/urandom | base64 | tr -d '/+=' > ~/registry/password)
docker run --rm --entrypoint htpasswd httpd:2 -Bbn paylane "$(cat ~/registry/password)" > ~/registry/htpasswd
if ! docker inspect registry >/dev/null 2>&1; then
  docker run -d --restart=always --name registry \
    -v ~/registry/htpasswd:/auth/htpasswd:ro \
    -e REGISTRY_AUTH=htpasswd -e REGISTRY_AUTH_HTPASSWD_REALM=registry -e REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd \
    -p "$ADDR:5000:5000" -p 127.0.0.1:5000:5000 registry:2
  sleep 2
fi
docker login -u paylane --password-stdin localhost:5000 < ~/registry/password
demo/paylane/build.sh

CRED=$(vx registry-credential list --json | jq -r --arg r "$ADDR:5000" '.credentials[]? | select(.registry == $r) | .id' | head -n 1)
[ -n "$CRED" ] || CRED=$(vx registry-credential create "$ADDR:5000" --username paylane --password-stdin --name demo-registry --json < ~/registry/password | jq -r .id)
echo "registryCredential: $CRED"
