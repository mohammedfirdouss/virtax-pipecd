#!/bin/sh
# Regenerates virtax/gen from virtax/proto (virtax npm package, release 0.1.30).
# Needs protoc, protoc-gen-go and protoc-gen-go-grpc on PATH.
set -eu
cd "$(dirname "$0")"
MOD=github.com/mohammedfirdouss/virtax-pipecd/virtax/gen

pkg() {
  case "$1" in
    virtax/not_given.proto) echo "$MOD;vxpb" ;;
    virtax/control/*) f=$(basename "$1" .proto); echo "$MOD/control/$f;${f}pb" ;;
    virtax/*/*) d=$(basename "$(dirname "$1")"); echo "$MOD/$d;vx${d}pb" ;;
  esac
}

# virtax/files is the guest's own file protocol: no control proto imports it,
# and protoc rejects it as shipped (a method answers a type named as itself).
files=$(cd proto && find virtax -name '*.proto' ! -path 'virtax/files/*' | sort)
mflags=""
for f in $files; do
  mflags="$mflags --go_opt=M$f=$(pkg "$f") --go-grpc_opt=M$f=$(pkg "$f")"
done

rm -rf gen && mkdir gen
# shellcheck disable=SC2086
protoc -I proto \
  --go_out=gen --go_opt=module=$MOD \
  --go-grpc_out=gen --go-grpc_opt=module=$MOD \
  $mflags $files
