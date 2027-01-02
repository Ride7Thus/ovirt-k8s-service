# Building the images

There are three images, and each can be built from the sources:

| Image | Made by | What it is |
|---|---|---|
| [Node image](#the-node-image) | `make node-image` | a VM disk (qcow2); the VMs of the clusters start from it |
| [Service image](#the-service-image) | `make image` | the container of `ovirt-k8s-service` |
| UI image | `make image` in [ovirt-k8s-service-ui](https://github.com/Ride7Thus/ovirt-k8s-service-ui) | the container of the web UI, see its `docs/install.md` |

The build machine needs `make`, and podman or docker. Compilers, QEMU and the packaging tools run in containers.

## The node image

A cloud image of a Linux distribution with containerd, the kubelet, kubeadm, `ovks-node` and every
container image a cluster starts with. A node downloads nothing, so clusters work without access to
the internet; the build does need it.

| `OS=` | |
|---|---|
| `rocky-9` | Rocky Linux 9, the default |
| `debian-13` | Debian 13 |
| `ubuntu-24.04` | Ubuntu 24.04 LTS |
| `ubuntu-26.04` | Ubuntu 26.04 LTS |

The catalog can have all of them for one version of Kubernetes. The control plane of a cluster has
one, and each node group can have another; it is chosen when they are created.

### What you need

- About 10 GB of free disk space, and 4 GB of memory for the VM of the build (the test: 4 GB for its two VMs).
- `/dev/kvm`, if you can. Without it QEMU emulates the processor: the build then takes about
  half an hour on a 10-core laptop, and the test longer. Only x86_64 images are made, on any machine.
- Access to `pkgs.k8s.io`, `download.docker.com`, `registry.k8s.io` and `quay.io`, and to the servers of the distribution:
  `dl.rockylinux.org` and the mirrors of Rocky Linux; `cloud.debian.org` and `deb.debian.org`; or `cloud-images.ubuntu.com`,
  `archive.ubuntu.com` and `security.ubuntu.com`.

### Build and test

```bash
git clone https://github.com/Ride7Thus/ovirt-k8s-service.git
cd ovirt-k8s-service
make node-image OS=debian-13
make test-node-image OS=debian-13
```

`make node-image` leaves two files in `dist/`; keep them together:

- `ovks-node-<version>-<os>.x86_64.qcow2`: the image;
- `ovks-node-<version>-<os>.x86_64.json`: its SHA-256, the kernel, all packages, and the container images with their digests.

`make test-node-image` starts a cluster of two VMs from the image, without the internet. It checks
that both nodes become ready, that pods on different nodes exchange packets of the full MTU, that
DNS answers, and that a node comes back after a restart. The consoles of the VMs are in
`dist/test-node-image/<os>/`.

For another release of Kubernetes than the one in `node-image/versions` add it to each command. Clusters
are upgraded one minor version at a time, and this tries it: the control plane VM of a cluster of
the old image is gone, and one of the new image goes on with its data:

```bash
make node-image OS=debian-13 KUBERNETES=1.36.8
make node-image OS=debian-13
make test-node-upgrade OS=debian-13 FROM=1.36.8
```

`make test-node-restore OS=debian-13` tries a [backup](../README.md#backups-of-the-clusters) of a cluster: its
control plane VM is gone with the data disk, and another one starts from the backup.

### Change what is in it

[`node-image/versions`](../node-image/versions) has the versions, the same for every operating system:

| Key | |
|---|---|
| `kubernetes` | the release, for example `1.37.4`. Another patch release is just another number. Another minor version also needs a service that supports it: the others are refused when the image is imported |
| `containerd` | the version of the package `containerd.io` |

[`node-image/os/<os>`](../node-image/os) has the cloud image the build starts from:

| Key | |
|---|---|
| `base`, `base_sum` | its address and checksum (`sha256:` or `sha512:`), from the file of checksums next to it. Old images disappear from the mirrors: a 404 at the start of the build means it is time for a newer one |
| `family` | `el` or `debian`: which of the scripts `node-image/<family>.sh` is used |

Other changes:

- **Packages:** the function `install_packages` in `node-image/el.sh` or `node-image/debian.sh`.
- **Files:** everything below `node-image/files/etc`, and `node-image/files-<family>/etc`, goes to `/etc` of the image.
- **More container images:** add `crictl pull` in the step `images` of [`node-image/provision.sh`](../node-image/provision.sh). All images there are pinned, so
  the kubelet never removes them.
- **Your own certificate authority**, for example of a registry: put the certificate into
  `node-image/files-el/etc/pki/ca-trust/source/anchors/` and call `update-ca-trust` at the end of `install_packages`.
  For Debian and Ubuntu put it into `node-image/files-debian/etc/ssl/ovks/<name>.crt`, and at the end of `install_packages`
  copy it to `/usr/local/share/ca-certificates/` and call `update-ca-certificates`.

Do not put passwords or keys into the image: every VM made from it has them. Do not enable
`ovks-node.service` in it: cloud-init does that on the first boot.

### Use it

Copy both files to the host of the engine and, with the service running,

```bash
ovirt-k8s-service-setup node-image --file /root/ovks-node-1.37.4-debian-13.x86_64.qcow2 --storage-domain <name>
```

This uploads the image, makes the template `ovks-node-<version>-<os>-<checksum>` and enters it in the
catalog of the Kubernetes versions. The first operating system of a version is its default one.

If the catalog already has this minor version with this operating system, the template is replaced:
new clusters and node groups start from the new one. Clusters and node groups that exist keep theirs,
also for the VMs they start later, until you upgrade them.

### When the build fails

The console of the VM is in the volume `ovirt-k8s-service-go-cache`:

```bash
docker run --rm -v ovirt-k8s-service-go-cache:/cache:ro alpine:3 cat /cache/node-image/build-debian-13.log
```

Lines with `== <seconds>s <step>` show how far it came: `updates`, `packages`, `images`, `manifest`,
`clean`, `done`. The reason is usually just after the last of them.

## The service image

The static binaries of the service and the public certificate authorities, without an operating system. There
is no shell in it: `podman logs ovirt-k8s-service` has the log, `ovirt-k8s-service-setup` runs on the host.

```bash
make image                    # for the architecture of this machine
make image GOARCH=amd64       # for x86_64, on any machine
make image-tar rpm GOARCH=amd64   # and as RPMs, with the image in the package -image
```

The packages are in `dist/rpmbuild/RPMS/`. On the host of the engine, install
`ovirt-k8s-service-podman` or `-docker` together with `ovirt-k8s-service-image`. To use an image from
your own registry instead, name it in `/etc/ovirt-k8s-service/container.env` and pull it: the unit
never does.
