#!/bin/bash
# `make test-node-restore`, in the container of Containerfile: a cluster is backed up as the service does it,
# its control plane VM is lost with the disk that has the data, and another one starts from the backup on an
# empty disk. The worker stays.
#   node-image/test-restore.sh <a file of node-image/os> [several]
# several: as the first one of several control plane nodes, whose data is on the disk of the VM.
# With $AGENT, a file, the VMs have that ovks-node instead of the one of the image.
# Without /dev/kvm it takes a long time.
set -euo pipefail
here=node-image
. $here/versions
kubernetes=${KUBERNETES:-$kubernetes}
image=$PWD/dist/ovks-node-$kubernetes-$1.x86_64.qcow2
work=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || :; rm -rf "${work:?}"' EXIT
. $here/qemu.sh
. $here/cluster.sh
checked "$image"
authorities
answer() { jq -n --argjson files "$files" --argjson disk "$1" '{files: $files, data_disk: ({path: "/var/lib/etcd"} + $disk)}'; }
lost=6f1c2d3e-0000-4000-8000-0123456789ab
fresh=6f1c2d3e-0000-4000-8000-0123456789ac

# 10.0.0.9 is the address of the load balancer: the control plane VM takes it
init first 10.0.0.1 "$kubernetes"
join worker
seed worker join 10.0.0.2 52:54:00:00:00:02 "$image" 10.0.0.9 ""
mkdir "$work/extra"
cp dist/snapshot "$work/extra/"
seed first init 10.0.0.1 52:54:00:00:00:01 "$image" 127.0.0.1 check-before.sh "$(answer "{\"id\": \"$lost\", \"may_be_empty\": true}")"
qemu-img create -q -f raw "$work/transfer" 1G

out=dist/test-node-restore/$1
mkdir -p "$out"
: > "$work/result"
MAC=52:54:00:00:00:02 machine "$work/worker.qcow2" "$work/worker.iso" 1536 \
    -netdev "stream,id=n0,server=on,addr.type=unix,addr.path=$work/net" -serial "file:$out/worker.log" &
worker=$!
until [ -S "$work/net" ]; do kill -0 $worker; sleep 0.2; done
tail -f -n +1 "$work/result" &
# control_plane <name> <MAC> <disk, or ""> <log>: until it is turned off; the engine shows the id of a disk as its serial number
control_plane() {
    local data=()
    if [ -n "$3" ]; then
        [ -e "$work/$3" ] || qemu-img create -q -f qcow2 "$work/$3" 10G
        data=(-drive "file=$work/$3,if=none,id=data,format=qcow2,cache=unsafe" -device "scsi-hd,drive=data,serial=$3,device_id=$3")
    fi
    MAC=$2 machine "$work/$1.qcow2" "$work/$1.iso" 2560 -netdev "stream,id=n0,server=off,addr.type=unix,addr.path=$work/net" \
        -device virtio-scsi-pci "${data[@]}" \
        -drive "file=$work/transfer,if=none,id=transfer,format=raw,cache=unsafe" -device scsi-hd,drive=transfer,serial=transfer,device_id=transfer \
        -device virtio-serial-pci -chardev "file,id=result,path=$work/result,append=on" \
        -device virtserialport,chardev=result,name=ovks.result -serial "file:$out/$4.log"
    sleep 1
}
control_plane first 52:54:00:00:00:01 $lost first
grep -q 'the control plane dies$' "$work/result"

# the disk of the first one is not used again
tar -xf "$work/transfer" -C "$work/extra" snapshot.db
snapshot=$work/extra/snapshot.db
described=$(jq -n --argjson size "$(stat -c %s "$snapshot")" --arg sum "$(sha256sum "$snapshot" | cut -d' ' -f1)" \
    '{id: "6f1c2d3e-0000-4000-8000-0123456789ad", size_bytes: $size, sha256: $sum}')
action=init more=$(answer "$(jq -n --arg id $fresh --argjson snapshot "$described" '{id: $id, may_be_empty: false, snapshot: $snapshot}')")
if [ "${2:-}" = several ]; then
    action=restore fresh='' more=$(jq -n --argjson files "$files" --argjson snapshot "$described" '{files: $files, snapshot: $snapshot}')
fi
init second 10.0.0.3 "$kubernetes" addon
seed second $action 10.0.0.3 52:54:00:00:00:03 "$image" 127.0.0.1 check-restored.sh "$more"
control_plane second 52:54:00:00:00:03 "$fresh" second
grep -q 'the control plane restarts$' "$work/result"
control_plane second 52:54:00:00:00:03 "$fresh" second-restarted
grep -q '^== [0-9]*s complete$' "$work/result"
