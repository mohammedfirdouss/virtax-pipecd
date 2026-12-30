#!/bin/sh
# Builds the PayLane releases and pushes them to REGISTRY (default: the
# cluster's registry, as the machine it runs on reaches it).
set -eu
cd "$(dirname "$0")"
REGISTRY=${REGISTRY:-localhost:5000}
build() {
  v=$1; shift
  docker build -q -t "$REGISTRY/paylane:$v" --build-arg VERSION="$v" "$@" .
  docker push -q "$REGISTRY/paylane:$v"
}
build v1   --build-arg SCHEMA=1
build v2   --build-arg SCHEMA=2 --build-arg READS_IMPORTS=false
build v2.1 --build-arg SCHEMA=2 --build-arg LEAK_MIB=16
build v2.2 --build-arg SCHEMA=2
build v2.3 --build-arg SCHEMA=2
build v2.4 --build-arg SCHEMA=2 --build-arg RECEIPT_WIDTH=6
build v2.5 --build-arg SCHEMA=2 --build-arg FAIL_EVERY=5
