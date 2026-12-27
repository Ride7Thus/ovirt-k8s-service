#!/bin/sh
# Puts kubeadm, etcd, kube-apiserver and kubectl for the tests into a directory, once.
# Usage: kubernetes-binaries.sh <directory>
set -eu

dir=$1
case $(uname -m) in
x86_64)
	arch=amd64
	kubeadm=f1f1220ac7efed54cae24a273207986317677c086f45c0ef95e4359b20bd7acd
	envtest=1d1c453633b72c161a5d5a886cde7ac850be1a2ac796a9e1d4ffacacc64868295bdd2d57aa66cd0c158f5ce510f5dfe3fbc61ac21bd3dcfb875bd70658aa663a
	;;
aarch64)
	arch=arm64
	kubeadm=ca49dc50d601a6bce96417140d8fdd48d6bdadaf8a685c714bd2d8e0221fcc32
	envtest=ae6a670502988200b0131c943758cfd3d3a58cf4e6247ef7f0e6a6467f1cd9a333c802e86101f0446b1b92a0e327387224e1e44fe1a4693da0929c6e529cfe9a
	;;
*)
	echo "no binaries for $(uname -m)" >&2
	exit 1
	;;
esac

[ ! -e "$dir/done" ] || exit 0
new=$(mktemp -d)
trap 'rm -rf "$new"' EXIT
curl -fsSL --retry 3 -o "$new/kubeadm" "https://dl.k8s.io/release/v1.37.4/bin/linux/$arch/kubeadm"
curl -fsSL --retry 3 -o "$new/envtest.tar.gz" \
	"https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v1.37.0/envtest-v1.37.0-linux-$arch.tar.gz"
echo "$kubeadm  $new/kubeadm" | sha256sum -c - >&2
echo "$envtest  $new/envtest.tar.gz" | sha512sum -c - >&2
mkdir -p "$dir"
tar -xzf "$new/envtest.tar.gz" -C "$dir" --strip-components=2 --no-same-owner
install -m 0755 "$new/kubeadm" "$dir/kubeadm"
touch "$dir/done"
