#!/bin/sh
# Renders the manifests of the CNI into internal/addons, in the image of helm.
set -eu

version=1.20.6
sha256=f7039072dc5b78e038aa6327deb37f6e74f9a0a659b9a2113e9616aab750d46a
kubernetes=1.37.4
dir=internal/addons

new=$(mktemp -d)
trap 'rm -rf "$new"' EXIT
wget -q -O "$new/cilium.tgz" "https://helm.cilium.io/cilium-$version.tgz"
echo "$sha256  $new/cilium.tgz" | sha256sum -c - >&2
helm template cilium "$new/cilium.tgz" --namespace kube-system --kube-version "$kubernetes" \
	-f "$dir/cilium-values.yaml" >"$new/manifests"
{
	echo "# Cilium $version, rendered by \`make addons\` with cilium-values.yaml. Do not edit."
	cat "$new/manifests"
} >"$new/cilium.yaml"
cp "$new/cilium.yaml" "$dir/cilium.yaml"
