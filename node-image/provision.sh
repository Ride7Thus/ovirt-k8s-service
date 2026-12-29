#!/bin/bash
# Runs in the VM that becomes the image, from the seed of build.sh, once cloud-init is done.
#   provision.sh <directory of the seed>
set -euo pipefail
seed=$1
. "$seed/versions"
. "$seed/os"
minor=${kubernetes%.*}
manifest=$(mktemp)
say() { echo "== $(cut -d. -f1 /proc/uptime)s $*"; }
again() { for i in 1 2 3 4; do "$@" && return; sleep $((i * 5)); done; "$@"; }
# update_system, which sets $kernel, install_packages, list_packages and clean_system
# shellcheck source=/dev/null
. "$seed/$family.sh"

say "updates"
# now: the modules of the running kernel go away with it
modprobe -a overlay br_netfilter
update_system

say "packages"
cp -r "$seed/files/etc/." "$seed/files-$family/etc/." /etc/
install_packages
# the package brings a configuration without CRI
pause=$(kubeadm config images list --kubernetes-version "v$kubernetes" | grep /pause:)
sed "s|@PAUSE@|$pause|" "$seed/files/etc/containerd/config.toml" > /etc/containerd/config.toml
systemctl enable containerd.service kubelet.service qemu-guest-agent.service
systemctl disable ovks-node.service 2>/dev/null || :
sysctl -q --system
systemctl restart containerd.service

say "images"
{ kubeadm config images list --kubernetes-version "v$kubernetes"; cat "$seed/images"; } | while read -r image; do
    again crictl pull "$image" >/dev/null
done
# the kubelet never deletes them: a node may have no registry
ctr -n k8s.io images list -q | while read -r image; do
    ctr -n k8s.io images label "$image" io.cri-containerd.pinned=pinned >/dev/null
done

say "manifest"
jq -n --arg os "$os" --arg base "${base##*/}" --arg kubernetes "$kubernetes" --arg kernel "$kernel" \
    --argjson images "$(crictl images -o json | jq '[.images[] | .repoTags[0] as $t | .repoDigests[] | {name: ($t // .), digest: .}] | sort_by(.digest)')" \
    --argjson packages "$(list_packages | sort | jq -R . | jq -s .)" \
    '{os: $os, base: $base, kubernetes: $kubernetes, kernel: $kernel, images: $images, packages: $packages}' > "$manifest"
# the same names on every node, whatever its version: internal/addons/system.yaml
for image in $(kubeadm config images list --kubernetes-version "v$kubernetes" | grep -E '/(kube-proxy|coredns):'); do
    name=${image##*/}
    name=ovks.internal/${name%%:*}:node
    ctr -n k8s.io images tag "$image" "$name" >/dev/null
    ctr -n k8s.io images label "$name" io.cri-containerd.pinned=pinned >/dev/null
done
systemctl stop kubelet.service containerd.service

say "clean"
clean_system
rm -rf /var/log/journal/* /var/log/audit/* /root/.ssh /etc/ssh/ssh_host_* /etc/hostname /var/lib/systemd/random-seed
cloud-init clean --logs --machine-id --configs all
: > /etc/machine-id
sync
fstrim -av

# the port of build.sh; the last line tells that all of it is there
cat "$manifest" > /dev/virtio-ports/ovks.result
rm -f "$manifest"
echo > /dev/virtio-ports/ovks.result
echo complete > /dev/virtio-ports/ovks.result
say "done"
