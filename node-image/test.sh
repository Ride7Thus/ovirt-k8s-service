#!/bin/bash
# `make test-node-image`, in the container of Containerfile: a cluster of two VMs from the image,
# without access to the internet. Their network has the MTU of an OVN one. ovks-node of the image
# joins them, the service is made up (test/server.py).
#   node-image/test.sh <a file of node-image/os>
# Without /dev/kvm it takes a long time.
set -euo pipefail
here=node-image
. $here/versions
kubernetes=${KUBERNETES:-$kubernetes}
image=$PWD/dist/ovks-node-$kubernetes-$1.x86_64.qcow2
work=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || :; rm -rf "$work"' EXIT
. $here/qemu.sh
. $here/cluster.sh
checked "$image"

init control-plane 10.0.0.1 "$kubernetes"
join worker
seed control-plane init 10.0.0.1 52:54:00:00:00:01 "$image" 10.0.0.1 check.sh
seed worker join 10.0.0.2 52:54:00:00:00:02 "$image" 10.0.0.1 ""

out=dist/test-node-image/$1
mkdir -p "$out"
: > "$work/result"
# the network between the two VMs, and to nowhere else
MAC=52:54:00:00:00:01 machine "$work/control-plane.qcow2" "$work/control-plane.iso" 2560 \
    -netdev "stream,id=n0,server=on,addr.type=unix,addr.path=$work/net" \
    -device virtio-serial-pci -chardev "file,id=result,path=$work/result" \
    -device virtserialport,chardev=result,name=ovks.result -serial "file:$out/control-plane.log" &
first=$!
until [ -S "$work/net" ]; do kill -0 $first; sleep 0.2; done
worker() {
    MAC=52:54:00:00:00:02 machine "$work/worker.qcow2" "$work/worker.iso" 1536 \
        -netdev "stream,id=n0,server=off,addr.type=unix,addr.path=$work/net" \
        -monitor "unix:$work/monitor,server=on,wait=off" -serial "file:$out/$1.log"
}
# check.sh turns it off and wants it back
{ worker worker; worker worker-restarted; } &
{
    until grep -q 'the worker restarts$' "$work/result"; do sleep 1; done
    echo system_powerdown | socat - "unix-connect:$work/monitor" >/dev/null
} &
tail -f -n +1 "$work/result" &
wait $first
sleep 1
grep -q '^== [0-9]*s complete$' "$work/result"
