#!/bin/bash
# `make test-node-image`, in the container of Containerfile: a cluster of two VMs from the image,
# without access to the internet. Their network has the MTU of an OVN one. ovks-node of the image
# joins them, the service is made up (test/server.py).
#   node-image/test.sh <a file of node-image/os>
# Without /dev/kvm it takes a long time.
set -euo pipefail
here=node-image
. $here/versions
image=$PWD/dist/ovks-node-$kubernetes-$1.x86_64.qcow2
work=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || :; rm -rf "$work"' EXIT
. $here/qemu.sh
echo "$(jq -r .sha256 "${image%.qcow2}.json")  $image" | sha256sum -c - >/dev/null

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=localhost -addext subjectAltName=DNS:localhost \
    -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null

# the timeouts are for an emulated processor
timeouts='timeouts: {controlPlaneComponentHealthCheck: 15m, kubeletHealthCheck: 15m, kubernetesAPICall: 5m, discovery: 15m, tlsBootstrap: 15m}'
socket='criSocket: unix:///run/containerd/containerd.sock'
cat > "$work/init.yaml" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint: {advertiseAddress: 10.0.0.1}
nodeRegistration: {name: control-plane, $socket}
bootstrapTokens: [{token: abcdef.0123456789abcdef, ttl: 24h}]
$timeouts
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v$kubernetes
controlPlaneEndpoint: api.ovks.internal:6443
networking: {podSubnet: 10.244.0.0/16, serviceSubnet: 10.96.0.0/12}
EOF
cat > "$work/join.yaml" <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
nodeRegistration: {name: worker, $socket}
discovery:
  bootstrapToken: {token: abcdef.0123456789abcdef, apiServerEndpoint: "api.ovks.internal:6443", unsafeSkipCAVerification: true}
$timeouts
EOF

# seed <name> <action> <address> <MAC>
seed() {
    local dir=$work/$1
    mkdir "$dir"
    cp $here/test/* internal/addons/cilium.yaml "$work"/tls.* "$dir"
    jq -n --arg action "$2" --arg name "$1" --rawfile config "$work/$2.yaml" '{action: $action, node_name: $name,
        provider_id: "ovirt://test", files: [], kubeadm_config: $config, hosts: [{ip: "10.0.0.1", names: ["api.ovks.internal"]}],
        hosts_after: []}' > "$dir/bootstrap.json"
    printf 'instance-id: %s\nlocal-hostname: %s\n' "$1" "$1" > "$dir/meta-data"
    cat > "$dir/network-config" <<EOF
version: 2
ethernets: {eth0: {match: {macaddress: "$4"}, addresses: [$3/24], gateway4: 10.0.0.254,
    nameservers: {addresses: [10.0.0.254]}, mtu: 1442}}
EOF
    # as the service writes it for the VMs
    jq -n --rawfile ca "$work/tls.crt" --arg name "$1" '{
        bootcmd: ["mkdir -p /run/seed", "mount -o ro /dev/disk/by-label/cidata /run/seed",
            "systemd-run --no-block --unit test-server python3 /run/seed/server.py /run/seed/bootstrap.json"],
        write_files: [
            {path: "/etc/ovirt-k8s-service/node.json", permissions: "0600", content: ({server: "https://localhost:8443",
                vm_id: "11111111-1111-1111-1111-111111111111", vm_name: $name, instance_token: "made-up"} | tostring)},
            {path: "/etc/pki/ovirt-k8s-service/ca.pem", permissions: "0644", content: $ca}],
        runcmd: ([["systemctl", "enable", "--now", "ovks-node.service"]] + if $name == "worker" then [] else
            ["systemd-run --no-block --unit test-check bash /run/seed/check.sh"] end)}' > "$dir/body"
    { echo '#cloud-config'; cat "$dir/body"; } > "$dir/user-data"
    xorriso -as mkisofs -quiet -V cidata -J -R -o "$dir.iso" "$dir" 2>/dev/null
    # as large as the disk of a real node
    qemu-img create -q -f qcow2 -F qcow2 -b "$image" "$work/$1.qcow2" 30G
}
seed control-plane init 10.0.0.1 52:54:00:00:00:01
seed worker join 10.0.0.2 52:54:00:00:00:02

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
