#!/bin/bash
# `make node-image`, in the container of Containerfile: the VM image of the nodes. The cloud image of a
# system boots in QEMU, provision.sh changes it from inside, and what is left is packed.
#   node-image/build.sh <cache directory> <version of ovirt-k8s-service> <system, a file of os/>
# Without /dev/kvm QEMU emulates the processor: minutes become an hour.
set -euo pipefail
cache=$1/node-image
version=$2
os=$3
here=node-image
[ -f "$here/os/$os" ] || { echo "OS is one of: $(cd $here/os && echo *)" >&2; exit 1; }
. $here/versions
kubernetes=${KUBERNETES:-$kubernetes}
# shellcheck source=/dev/null
. "$here/os/$os"
out=dist/ovks-node-$kubernetes-$os.x86_64
log=$cache/build-$os.log
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir -p "$cache"
file=$cache/${base##*/}
if ! echo "${base_sum#*:}  $file" | "${base_sum%%:*}sum" -c -s 2>/dev/null; then
    curl -fsSL --retry 3 -o "$file.new" "$base"
    echo "${base_sum#*:}  $file.new" | "${base_sum%%:*}sum" -c -
    mv "$file.new" "$file"
fi

mkdir "$work/seed"
cp -r $here/files "$here/files-$family" $here/provision.sh "$here/$family.sh" "$work/seed"
printf 'kubernetes=%s\ncontainerd=%s\n' "$kubernetes" "$containerd" > "$work/seed/versions"
{ echo "os=$os"; cat "$here/os/$os"; } > "$work/seed/os"
case $family in
    el) cp dist/rpmbuild/RPMS/x86_64/ovirt-k8s-service-node-*.rpm "$work/seed/ovks-node.rpm" ;;
    debian) deb=$work/deb
        install -D -m 0755 dist/ovks-node "$deb/usr/bin/ovks-node"
        install -D -m 0644 packaging/systemd/ovks-node.service "$deb/usr/lib/systemd/system/ovks-node.service"
        install -D -m 0644 packaging/systemd/ovks-link.service "$deb/usr/lib/systemd/system/ovks-link.service"
        install -D -m 0644 LICENSE "$deb/usr/share/doc/ovirt-k8s-service-node/copyright"
        install -d -m 0755 "$deb/etc/pki/ovirt-k8s-service"
        mkdir "$deb/DEBIAN"
        cat > "$deb/DEBIAN/control" <<EOF
Package: ovirt-k8s-service-node
Version: $version
Architecture: amd64
Maintainer: Ride7Thus
Homepage: https://github.com/Ride7Thus/ovirt-k8s-service
Description: Node agent of ovirt-k8s-service, for the image of the cluster VMs
EOF
        dpkg-deb --root-owner-group -Zxz -b "$deb" "$work/seed/ovks-node.deb" >/dev/null ;;
esac
# the images of the CNI and of the volumes, by digest as in their manifests
{
    sed -n 's/^ *image: "\(.*\)"$/\1/p' internal/addons/cilium.yaml internal/addons/volumes.yaml
    sed -n 's/^const DriverImage = "\(.*\)"$/\1/p' internal/addons/volumes.go
} | sort -u > "$work/seed/images"
echo "instance-id: build" > "$work/seed/meta-data"
cat > "$work/seed/user-data" <<'EOF'
#cloud-config
# no account stays in the image
users: []
bootcmd:
  # it hangs up the terminal that provision.sh writes to, and so ends it when the machine is fast
  - systemctl mask --runtime --now serial-getty@ttyS0.service
  - mkdir -p /run/seed
  - mount -o ro /dev/disk/by-label/cidata /run/seed
runcmd:
  # after cloud-init, whose traces it removes
  - systemd-run --no-block --collect -p After=cloud-final.service -p StandardOutput=tty -p StandardError=tty -p TTYPath=/dev/ttyS0
    -p ExecStopPost=/usr/sbin/poweroff bash /run/seed/provision.sh /run/seed
EOF
xorriso -as mkisofs -quiet -V cidata -J -R -o "$work/seed.iso" "$work/seed" 2>/dev/null

# the disks of the base images are from 3 GiB on; cloud-init grows the file system
qemu-img create -q -f qcow2 -F qcow2 -b "$file" "$work/disk.qcow2" 10G
. $here/qemu.sh
machine "$work/disk.qcow2" "$work/seed.iso" 4096 -netdev user,id=n0 \
    -device virtio-serial-pci -chardev "file,id=result,path=$work/result" \
    -device virtserialport,chardev=result,name=ovks.result -serial stdio </dev/null | tee "$log" |
    grep --line-buffered -a '^== \|rror\|ailed' || :
if [ "$(tail -n 1 "$work/result")" != complete ]; then
    # the start of the last step has the reason, the end of the log is only the shutdown
    awk '/^== /{step = ""} {step = step $0 "\n"} END {printf "%s", step}' "$log" | grep -av 'audit: ' | head -n 60 | cut -c 1-400
    echo "the image was not finished" >&2
    exit 1
fi

echo "== packing"
qemu-img convert -c -W -m 8 -O qcow2 "$work/disk.qcow2" "$out.qcow2.new"
mv "$out.qcow2.new" "$out.qcow2"
sed '$d' "$work/result" | jq --arg service "$version" --arg sha256 "$(sha256sum "$out.qcow2" | cut -d' ' -f1)" \
    --arg built "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '{sha256: $sha256, built: $built, service: $service} + .' > "$out.json"
ls -lh "$out.qcow2" "$out.json"
