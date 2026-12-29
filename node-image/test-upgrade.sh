#!/bin/bash
# `make test-node-upgrade`, in the container of Containerfile: the control plane VM of a cluster dies, and
# another one, from a newer image, goes on with the disk that has the data. The worker stays.
#   node-image/test-upgrade.sh <a file of node-image/os> [version of Kubernetes before]
# Without /dev/kvm it takes a long time.
set -euo pipefail
here=node-image
. $here/versions
kubernetes=${KUBERNETES:-$kubernetes}
before=${2:-$kubernetes}
old=$PWD/dist/ovks-node-$before-$1.x86_64.qcow2
new=$PWD/dist/ovks-node-$kubernetes-$1.x86_64.qcow2
work=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || :; rm -rf "$work"' EXIT
. $here/qemu.sh
. $here/cluster.sh
checked "$old"
checked "$new"

# the authorities are kept by the service: the same for every VM
mkdir -p "$work/pki/etcd"
for name in ca etcd/ca front-proxy-ca; do
    openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=${name%/*}" -addext keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign \
        -keyout "$work/pki/$name.key" -out "$work/pki/$name.crt" 2>/dev/null
done
openssl genrsa -out "$work/pki/sa.key" 2048 2>/dev/null
openssl rsa -in "$work/pki/sa.key" -pubout -out "$work/pki/sa.pub" 2>/dev/null
files='[]'
for name in ca.crt ca.key etcd/ca.crt etcd/ca.key front-proxy-ca.crt front-proxy-ca.key sa.key sa.pub; do
    files=$(jq --arg path "/etc/kubernetes/pki/$name" --rawfile content "$work/pki/$name" '. + [{path: $path, mode: "0600", content: $content}]' <<<"$files")
done
disk=6f1c2d3e-0000-4000-8000-0123456789ab
answer() { jq -n --argjson files "$files" --arg id "$disk" --argjson empty "$1" '{files: $files, data_disk: {id: $id, path: "/var/lib/etcd", may_be_empty: $empty}}'; }

# 10.0.0.9 is the address of the load balancer: the control plane VM takes it
init first 10.0.0.1 "$before"
init second 10.0.0.3 "$kubernetes" addon
join worker
seed first init 10.0.0.1 52:54:00:00:00:01 "$old" 127.0.0.1 check-before.sh "$(answer true)"
seed second init 10.0.0.3 52:54:00:00:00:03 "$new" 127.0.0.1 check-after.sh "$(answer false)"
seed worker join 10.0.0.2 52:54:00:00:00:02 "$old" 10.0.0.9 ""
qemu-img create -q -f qcow2 "$work/data.qcow2" 10G

out=dist/test-node-upgrade/$1
mkdir -p "$out"
: > "$work/result"
MAC=52:54:00:00:00:02 machine "$work/worker.qcow2" "$work/worker.iso" 1536 \
    -netdev "stream,id=n0,server=on,addr.type=unix,addr.path=$work/net" -serial "file:$out/worker.log" &
worker=$!
until [ -S "$work/net" ]; do kill -0 $worker; sleep 0.2; done
tail -f -n +1 "$work/result" &
# control_plane <name> <MAC> <log>: until it is turned off; the engine shows the id of a disk as its serial number
control_plane() {
    MAC=$2 machine "$work/$1.qcow2" "$work/$1.iso" 2560 -netdev "stream,id=n0,server=off,addr.type=unix,addr.path=$work/net" \
        -drive "file=$work/data.qcow2,if=none,id=data,format=qcow2,cache=unsafe" \
        -device virtio-scsi-pci -device "scsi-hd,drive=data,serial=$disk,device_id=$disk" \
        -device virtio-serial-pci -chardev "file,id=result,path=$work/result,append=on" \
        -device virtserialport,chardev=result,name=ovks.result -serial "file:$out/$3.log"
    sleep 1
}
control_plane first 52:54:00:00:00:01 first
grep -q 'the control plane dies$' "$work/result"
control_plane second 52:54:00:00:00:03 second
grep -q 'the control plane restarts$' "$work/result"
control_plane second 52:54:00:00:00:03 second-restarted
grep -q '^== [0-9]*s complete$' "$work/result"
