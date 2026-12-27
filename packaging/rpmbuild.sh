#!/bin/sh
# Builds the RPMs on EL9 from the binaries of `make build`, into dist/rpmbuild. `make rpm` runs
# it in a container.
#   packaging/rpmbuild.sh <version> [amd64|arm64]
# A version 0.1.0.dev0 gives the RPM version 0.1.0 with the release 0.1.dev0.
set -eu
full=${1:?version}
case ${2:-$(uname -m)} in
    amd64|x86_64) arch=x86_64 ;;
    arm64|aarch64) arch=aarch64 ;;
    *) echo "unknown architecture ${2:-}" >&2; exit 1 ;;
esac
case $full in
    *.dev*) version=${full%%.dev*}; release=0.1.dev${full##*.dev} ;;
    *) version=$full; release=1 ;;
esac
name=ovirt-k8s-service
top=$(pwd)/dist/rpmbuild

dnf -q -y install rpm-build systemd-rpm-macros tar gzip >/dev/null
rm -rf "$top"
mkdir -p "$top/SOURCES"
tar -czf "$top/SOURCES/$name-$version.tar.gz" --transform "s,^,$name-$version/," \
    dist/ovks-server dist/ovks-node packaging README.md LICENSE AUTHORS
rpmbuild -bb --target "$arch" --define "_topdir $top" --define "ks_version $version" \
    --define "ks_release $release" "packaging/$name.spec"
find "$top/RPMS" -name '*.rpm'
