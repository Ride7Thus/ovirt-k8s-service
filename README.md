# oVirt Kubernetes Service

ovirt-k8s-service (oVKS) creates Kubernetes clusters in oVirt and operates them, in the way of
AWS EKS: a cluster, its node groups and a kubeconfig. The VMs come from groups of
[ovirt-autoscaling](https://github.com/Ride7Thus/ovirt-autoscaling), the load balancer of the
Kubernetes API from [ovirt-provider-ovn](https://github.com/Ride7Thus/ovirt-provider-ovn).

**Status: early development.** The service makes clusters with one or three control plane VMs and
with node groups. It is being tested on a real oVirt before its first release.

| Program | |
|---|---|
| `ovks-server` | the service, on the engine host or a VM of its own |
| `ovks-node` | the node agent, in the image of the cluster VMs |

## Development

Everything runs in containers: the host needs only `make` and podman or docker.

```bash
make check                  # lint and tests, with PostgreSQL 12 and 18 and a Kubernetes API in containers
make generate               # Go code of the API contracts, after a change of one
make contracts-sync         # renew contracts/ from the checkouts of the neighbours in ..
make build                  # static binaries in dist/
make image-tar              # the service image, also as a file for the RPM -image
make rpm GOARCH=amd64       # RPMs for EL9 in dist/rpmbuild/RPMS/
make test-rpm               # installs, swaps and removes them on a made-up engine host
make node-image             # the VM image of the nodes, dist/ovks-node-*.qcow2 (OS=debian-13, ubuntu-24.04, ubuntu-26.04)
make test-node-image        # a cluster of two VMs from it, without the internet
make test-node-upgrade      # another VM takes over the data of its control plane (FROM=1.36.8)
make test-node-restore      # another VM starts from a backup of it (SEVERAL=1: as the first one of several control plane nodes)
```

The image of the nodes boots in QEMU while it is made. On a host with `/dev/kvm` that takes minutes;
without it the processor is emulated, and these commands take much longer. How to build and change
the images yourself: [docs/images.md](docs/images.md).

The API is described in [api/openapi/ovks-v1.yaml](api/openapi/ovks-v1.yaml). The Go types and the
server interface are generated from it, and the service checks every request against it.

## Installation

Releases have RPMs for EL9 (x86_64 and aarch64) with `SHA256SUMS`, and the image
`ghcr.io/ride7thus/ovirt-k8s-service:<version>`.

On the host of the engine, as root:

```bash
dnf install ./ovirt-k8s-service-<version>-1.el9.x86_64.rpm ./ovirt-k8s-service-common-<version>-1.el9.noarch.rpm
ovirt-k8s-service-setup db --engine     # a schema in the database of the engine, and the secret key
ovirt-k8s-service-setup engine-user     # the user ovirt-k8s-service@internal; asks for the password of admin@internal
ovirt-k8s-service-setup provider-ovn    # the account for ovirt-provider-ovn; asks for its password
systemctl start ovirt-k8s-service
curl --cacert /etc/pki/ovirt-engine/apache-ca.pem https://$(hostname -f)/ovirt-k8s-service-api/healthz
```

Then make a cluster configuration profile in ovirt-autoscaling for the groups of this service
(`POST /v2/cluster-profiles`) and set `[AUTOSCALING] cluster-configuration-profile-id`. Its limit counts for each
group: this service refuses groups that are larger. **Never make the limit smaller than a control plane VM:**
ovirt-autoscaling would delete it. Its data disk stays, but the cluster is down until the limit is larger again.

The VMs of the clusters reach this service, and it reaches them, only through the hosts they run on: see
[below](#connection-with-the-clusters) for what each host needs.

The nodes need a template with their image (`make node-image`: Rocky Linux 9, Debian 13 or Ubuntu with containerd, the
kubelet, kubeadm and all container images a cluster starts with; its `.json` lists the packages and
the digests). With the service running, put both files on the host of the engine and

```bash
ovirt-k8s-service-setup node-image --file /root/ovks-node-1.37.4-rocky-9.x86_64.qcow2 --storage-domain <name>
```

uploads it, makes the template `ovks-node-<version>-<os>-<checksum>` in the oVirt cluster `Default`
(`--cluster` for another) and enters it in the catalog of the Kubernetes versions. Node groups that
exist keep their template until you upgrade them (`POST /v1/node-groups/{id}/upgrade`, or in the UI):
then their nodes are drained and replaced one after another. So does the control plane, see
[below](#control-plane-its-data-and-upgrades). The catalog can have an image of each operating system for a version: the
control plane of a cluster and each of its node groups get one of them when they are created.

Every command of the setup can be run again. It keeps passwords and keys that are there;
`engine-user --rotate` makes a new password.

- **Database.** PostgreSQL 12 or later. `db --engine` prepares a server on the same host itself, and
  prints the SQL for the administrator of another one. `db --url` takes any other database. Several
  instances may share one; the controller of one of them is active.
- **The user of the service** gets the role SuperUser: ovirt-autoscaling lets no other in by default.
  With another `[AUTH] admin-role-id` there, `engine-user --role` gives that one. It also has to see
  the templates and the vNIC profiles.
- **The groups in ovirt-autoscaling** are managed by that user: nobody else can change the groups, launch templates and
  the notification target of the clusters there, and its UI shows them only when asked to, with a link to the cluster.
  An engine user that was deleted and added again is another one. Then release the objects on the host of
  ovirt-autoscaling with `ovirt-autoscaling-setup managed release --operator Kubernetes` and restart this service,
  which takes them over.
- **ovirt-provider-ovn** lets only `admin@internal` change networks by default. With another
  `auth-plugin` give the account with `provider-ovn --username`.

### On a VM of its own

The host of the engine is the usual place, also for dozens of clusters. A VM of its own keeps the
load of the service and its updates away from the engine: worth it for many clusters with
autoscaling, which takes about 100 MB for each of them. The VM has EL9, a static address and

- port 443 open for the host of the engine and the users, and port 9443 for
  [the hosts](#connection-with-the-clusters);
- a way to the engine on port 443 and to ovirt-provider-ovn on the ports of its services: 35357,
  9696 and its `octavia-port`;
- a certificate for its name in the Apache (`/etc/httpd/conf.d/ssl.conf`). One that the engine signs is
  the least work: ovirt-autoscaling and the UI trust its authority already.

  ```bash
  # on the VM
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$(hostname -f)" -keyout ovks.key -out ovks.req
  # on the host of the engine, with ovks.req in /etc/pki/ovirt-engine/requests: makes certs/ovks.cer
  /usr/share/ovirt-engine/bin/pki-enroll-request.sh --name=ovks --subject="/CN=<name of the VM>" --san=DNS:<name of the VM>
  ```

Copy `/etc/pki/ovirt-engine/ca.pem` of the engine to the VM. If its Apache has a certificate of another
authority, append `apache-ca.pem`. Then, on the VM as root:

```bash
dnf install ./ovirt-k8s-service-<version>-1.el9.x86_64.rpm ./ovirt-k8s-service-common-<version>-1.el9.noarch.rpm
# the certificate: SSLCertificateFile and SSLCertificateKeyFile in /etc/httpd/conf.d/ssl.conf
setsebool -P httpd_can_network_connect on     # SELinux: Apache may pass requests to the service
systemctl enable --now httpd
ovirt-k8s-service-setup host --engine-url https://<engine>/ovirt-engine --engine-ca-file /root/ca.pem
ovirt-k8s-service-setup db --url postgresql://<user>@<host>/<database>
ovirt-k8s-service-setup engine-user     # prints two commands for the host of the engine, then asks for the password
ovirt-k8s-service-setup provider-ovn
systemctl start ovirt-k8s-service
```

The [configuration profile](#installation) of ovirt-autoscaling is needed here as well.

`host` checks the certificates and writes the addresses; `--public-host` gives another name than
`hostname`, `--public-ca-file` the authorities of a certificate the engine has not signed. The
database can be on the VM, or a schema in the one of the engine if the VM may connect to it.
`engine-backup` saves only the latter: back up any other with `pg_dump`. For the UI, which stays on the
host of the engine, set `OVKS_URL=https://<name of the VM>/ovirt-k8s-service-api` in
`/etc/ovirt-k8s-service-ui/ui.env`.

### In a container

`ovirt-k8s-service-podman` and `ovirt-k8s-service-docker` run the image instead of the package
`ovirt-k8s-service`, with the same configuration, setup and unit. `dnf swap ovirt-k8s-service
ovirt-k8s-service-podman` goes from one to another, back to the package with `--allowerasing`: the image goes too.
The unit does not pull the image `localhost/ovirt-k8s-service:<version>`: install `ovirt-k8s-service-image`, or
name another one in `/etc/ovirt-k8s-service/container.env` and pull it.

### Backup

`engine-backup` saves the tables that are in the database of the engine, but not the files of this service.
Keep a copy of

- **`/etc/pki/ovirt-k8s-service/keys/secret.key`**: the private keys and tokens of the clusters are
  encrypted with it (AES-256-GCM) and lost without it;
- your own settings in `/etc/ovirt-k8s-service`. The accounts of the setup can be made again;
- `/var/lib/ovirt-k8s-service/backups`, the [backups of the clusters](#backups-of-the-clusters).

After a restore on a new host install the package, put the key back (mode `0600`, owned by
`ovirt-k8s-service`) and run the setup as above. It never replaces a lost key.

To move the service to another host, for example to [a VM of its own](#on-a-vm-of-its-own), set it up
there, but do not start it. Then

```bash
# on the old host
systemctl disable --now ovirt-k8s-service
pg_dump -Fc --no-owner --no-acl -n ovirt_k8s_service engine > ovks.dump     # as the user postgres
tar -C / -cf ovks.tar etc/pki/ovirt-k8s-service/keys var/lib/ovirt-k8s-service/backups
# on the new one, with both files; <role> is the user in `db --url`
psql -d <database> -c 'DROP SCHEMA ovirt_k8s_service CASCADE' \
    -c 'CREATE SCHEMA ovirt_k8s_service AUTHORIZATION <role>'               # as the user postgres
pg_restore -n ovirt_k8s_service --no-owner --role=<role> -d <database> ovks.dump
tar -C / -xf ovks.tar
chown -R ovirt-k8s-service: /etc/pki/ovirt-k8s-service/keys /var/lib/ovirt-k8s-service/backups
systemctl start ovirt-k8s-service
```

and take your own settings along. Then set `target` on [the hosts](#connection-with-the-clusters) to the new
address. The clusters go on all the time; ovirt-autoscaling gets the new address from the service itself. Never start the old one again: both would manage the same clusters.

To rotate the key, add a line with a higher number, `2 <32 random bytes in base64>`: new secrets use
it, the old ones still need the old line.

## Access

The API takes SSO tokens of the engine, `Authorization: Bearer` or `X-Auth-Token`, also the ones of
WebAdmin; `POST /v1/tokens` gives one for a user name and a password. The user must have the role
`[AUTH] admin-role-id`. The service asks the REST API of the engine as that user, so it needs no SSO
client of its own.

## Autoscaling

With `"autoscaling": true` (in the UI: the checkbox of the node group) the size of a node group
follows the pods, from `min_size` to `max_size`; `min_size` may be 0. The service runs the
[cluster-autoscaler](https://github.com/kubernetes/autoscaler) of Kubernetes for it, one process for
each cluster that has such a node group, beside itself and not in the cluster. It comes with the
package and the image.

- **More nodes** come when a pod waits because no node has room for it: what counts are the
  `requests` of the pods, not the load. Without `requests` nothing is ever too full.
- **A node goes** when for 10 minutes (`[CLUSTER_AUTOSCALER] scale-down-after`) less than half of it
  is requested and its pods fit on other nodes. It is drained first.
- A node **stays** as long as it has a pod that nothing would start again, a pod of `kube-system`
  without a PodDisruptionBudget (not counting DaemonSets), or one with the annotation
  `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`.
- While the nodes of a group are replaced after a change or an upgrade, none is removed for being idle.

Nobody else can set `desired_size` of such a group. In the cluster the ConfigMap
`cluster-autoscaler-status` of `kube-system` and the events of the waiting pods tell what the
cluster-autoscaler thinks.

## Thin clusters

A cluster with one control plane VM (`control_plane.replicas` 1) needs few resources: 2 vCPUs, 4 GB of
memory and 50 GB of disk beside its workers. What that means:

- The API of the cluster does not answer for some minutes when its VM fails or is upgraded. Pods that
  run go on; pods of a worker that fails meanwhile start elsewhere only afterwards, and no node group grows.
- All data of the cluster is on one disk. When that is lost, the cluster goes back to its last [backup](#backups-of-the-clusters).
- It can have 10 workers, counted by the `max_size` of its node groups together. The administrator
  can change that: `[NODES] thin-cluster-max`. A lower limit leaves the node groups that exist as they are.

Everything else is the same: node groups, autoscaling, persistent volumes, upgrades.

## Clusters with three control plane VMs

With `control_plane.replicas` 3 the cluster goes on when one of these VMs fails, and its API answers
during an upgrade. The number is chosen when the cluster is made and does not change later.

- Each VM has the data of the cluster (etcd) on its own disk; there is no data disk. Two of the three have to work.
- A VM that has not worked for 5 minutes is replaced, one at a time and only while the other two work.
  `health` has the problem `ControlPlaneUnhealthy` meanwhile.
- **When two do not work, the service replaces none of them:** they have the data. `health` has the problem
  `EtcdQuorumLost`; make the VMs run again in oVirt. Never delete them in that state. When two are lost for
  good, go back to the last [backup](#backups-of-the-clusters).
- An upgrade replaces the VMs one after another. When the first new one does not come up, it stops there,
  and the cluster works on with the other two.
- Nothing keeps the three VMs on different hosts yet. Look where they run: with two of them on one host,
  the cluster stops with that host.
- The service suspends the process `ReplaceUnhealthy` of the group in ovirt-autoscaling, and does so again
  when somebody resumes it: that process could replace all three at once.

## Connection with the clusters

No cluster needs a way to the service through its routers, and no floating IP or security group can cut the two
off from each other. The network of the nodes gets an address for the service, which every host answers by itself
and passes on over the management network:

    VM of a cluster --> address in its own network --> its host --> this service, port 9443

This needs

- ovirt-provider-ovn with the service proxy of networks. The service turns it on for the network of a cluster
  (`ovn_service_proxy_enabled`), and again if somebody turns it off; that is an event of the cluster;
- ovirt-ovn-metadata-agent 0.2.0 or later on **every host where nodes may run**, with the address of this
  service, an IP address, in `/etc/ovirt-ovn-metadata-agent/conf.d/50-ovirt-k8s-service.conf`:

  ```ini
  [SERVICE_PROXY]
  target = 192.0.2.10:9443
  ```

- port 9443 of this service open for the hosts:
  `firewall-cmd --permanent --add-port=9443/tcp && firewall-cmd --reload`;
- a network of OVN without a physical network for the nodes.

A VM on a host without the proxy never becomes a node: the cluster says that it has not asked for its configuration.

The port has only what the clusters need: the configuration of the nodes, the volumes of the cluster, and the
connections of the control plane VMs. Each of these VMs keeps one open (`ovks-link.service`, with a token signed by
the key of its cluster), and the service reaches the Kubernetes API only through them. The certificate of the port is
of an authority of the service itself, which is in its database. The load balancer with its floating IP stays, for
`kubectl` and for the users of the cluster. When the floating IP is gone, `health` has the problem `FloatingIPMissing`.

OVN tracks the connections of a network with a service proxy, as it does in one with security groups. In a network
that other VMs share this costs them a little of their throughput.

## Names in the network of the nodes

Where OVN serves names, the other VMs of the network reach the nodes of a cluster as `<node>.<domain>`, and its API as
`https://<cluster>-api.<domain>:6443` (`internal_endpoint` of the cluster; the certificate has the name). Pods reach
the VMs of this network that have a name, too. For that the service gives CoreDNS a zone for the domain, in which no name
has an IPv6 address: OVN knows only the IPv4 ones, and the resolver of Alpine would not find a name of which one of the
two is missing. A zone of your own for the same domain in the configuration of CoreDNS takes its place.

- It needs ovirt-provider-ovn with the extension `dns-integration`, which its administrator turns on
  (`[NETWORK] ovn-dns-enabled`) once **all hosts have an ovn-controller that answers correctly**: the one of
  OVN 22.09 that comes with oVirt 4.5 gives CoreDNS and systemd-resolved malformed answers.
- The service takes the domain of the network (`dns_domain`). When a cluster is created in a network that has none, the
  network gets the one of `[CLUSTERS] dns-domain`, by default `ovks.internal`; its other VMs then get this domain as
  their search list from DHCP. With `dns-domain` empty the service gives no network a domain.
- No cluster depends on it. Without the extension, or when the provider refuses, clusters are created and work
  the same, and `internal_endpoint` is `null`. A cluster from such a time keeps it so; its nodes get names as soon as
  their network has a domain.
- The names are only known in the network itself, not across its router.

## Network of the pods

Every cluster comes with Cilium, beside kube-proxy; the pods of different nodes talk through VXLAN. `hostPort`,
`NetworkPolicy` and the policies of Cilium, by HTTP and by the names of other hosts too, work. Policies that
open TLS connections (`terminatingTLS`, `originatingTLS`) do not: such connections get the answer 503.

## Persistent volumes

Name the storage domains the clusters may use, and restart the service:

```ini
[VOLUMES]
storage-domains = nfs-1, san-2
```

Every cluster then gets [ovirt-csi-driver](https://github.com/Ride7Thus/ovirt-csi-driver) and the StorageClass
`ovirt`, those that exist too. A PersistentVolumeClaim becomes a disk of oVirt, which follows its pod from node
to node and can be made larger while it is used. The cluster has no account of oVirt: the driver asks this
service, which gives a cluster only its own disks and attaches them only to its own VMs.

- The StorageClass is yours: change or delete it, or add others with the provisioner `csi.ovirt.org`. The service
  makes it once. Parameters: `storageDomainName` or `diskProfileName`, `thinProvisioning` (`true` by default) and
  `csi.storage.k8s.io/fstype` (`ext4` or `xfs`). Without a storage domain it is the one with the most free space.
- A volume can be used by one node at a time (`ReadWriteOnce`), and a node can have 128 of them.
- The engine gets at most 10 requests of this service at once, 5 of them for volumes: many new volumes take their
  time, about a minute for 40.
- When a node is lost or its VM is down, its pods start on another node with their volumes as soon as the engine
  says the VM is down, usually within two minutes. While the engine cannot reach the host, the volumes stay where
  they are: the VM may still be writing.
- A snapshot of a node's VM holds its volumes: they cannot move until the snapshot is deleted. `events` tells so
  (`VolumeNotDetached`).
- A cluster with volumes is only deleted when you ask for the deletion of its volumes too.
- With an empty `storage-domains` no new volumes can be made; clusters keep the driver and the volumes they have.
- The images of the driver are in the node images. Older node images download them from `ghcr.io` and
  `registry.k8s.io`; `driver-image` names the driver in a registry of your own.

## Control plane: its data, and upgrades

This is about [thin clusters](#thin-clusters); the upgrade is asked for in the same way with
[three control plane VMs](#clusters-with-three-control-plane-vms).

The data of a cluster (etcd) is on a disk of its own, `ovks-<id>-data`, 10 GiB in the storage domain
of the image of the nodes. **Do not delete or detach it:** the control plane VM can be replaced, this
disk cannot. When ovirt-autoscaling finds the VM down, it deletes the VM and starts another one, which
goes on with the disk. The API of the cluster does not answer for some minutes; the pods on the workers
keep running. CoreDNS moves to the workers as soon as there are any, so they can also still resolve names.

**Do not remove the VMs of a cluster in the engine either:** it deletes all disks of a VM with it, the
data disk and the persistent volumes that are attached to it too. When the data disk is gone, by that or
with its storage domain, `health` says so: [go back to a backup](#backups-of-the-clusters). The service
makes a new disk then. If the image of the nodes was lost too, put it into the catalog again first,
and upgrade the node groups afterwards.

An upgrade is the same on purpose: `POST /v1/clusters/{id}/upgrade`, or **Upgrade** in the UI.

- Without a version the cluster gets the image the catalog has now for its version
  (`upgrade_available` tells when it is another one).
- With `{"kubernetes_version": "1.38"}` it gets the next minor version: one at a time.
- Upgrade the node groups afterwards. Their nodes may be up to three minor versions behind.
- When no VM comes up with the new image, the cluster stays `UPDATING` and `status_reason` tells why. Put
  another image of the same version into the catalog and ask for the upgrade again.
- The cluster is backed up first. When that fails, the upgrade waits and `status_reason` tells why;
  delete that backup to go on without it. A cluster whose API does not answer is not backed up.
- The way back is that [backup](#backups-of-the-clusters), without what was changed since: an older
  version may not read what a newer one has written. Try a new version on another cluster first, and look
  for APIs your applications use that it does not have any more.

The local disk of the control plane VM is lost each time, with everything somebody has put there.

## Backups of the clusters

The service copies the data of every cluster (etcd) every 6 hours, and before an upgrade or a restore.
It keeps the last 12 of each cluster in `/var/lib/ovirt-k8s-service/backups`, compressed and encrypted
with `/etc/pki/ovirt-k8s-service/keys/secret.key`. The section `[BACKUPS]` changes that; have the directory
somewhere else than the storage domain of the data disks. `POST /v1/clusters/{id}/backups` makes one now.

A backup has all objects of the Kubernetes API, with the secrets in them. It does **not** have the data on
persistent volumes. It is of use only with the cluster it was made of: when that is deleted, so are its backups.
When a cluster cannot be backed up, its `health` has the problem `BackupFailed`.

`POST /v1/clusters/{id}/restore` with a `backup_id` goes back to one, when the data disk is lost or damaged,
two of three control plane VMs are lost, or an upgrade has gone wrong:

- The control plane VM is replaced, with a new data disk and the version of Kubernetes of the backup. The
  API does not answer for some minutes. The old data disk is deleted at the end.
- Of three control plane VMs all are deleted first: one that still runs would answer with the old data. A new
  one starts from the backup, and two others join it. A VM the engine cannot delete, because its host does not
  answer, holds the restore: `status_reason` names it. Confirm in WebAdmin that the host has been rebooted.
- **What was changed in the cluster since the backup is lost.** The controllers make the cluster fit to the
  old state again: they start pods that were deleted since, and stop ones that came since.
- Workers that joined after the backup are replaced. Node groups with a newer version than the backup are
  in the way: delete them first.
- Disks of persistent volumes made since stay in oVirt, but the cluster does not know them (see below). Volumes
  deleted since are gone, though the cluster has their objects again.

The name of such a disk in oVirt is `ovks-<first 8 characters of the cluster id>-pvc-…`. The cluster gets it back, with
its data, by a volume with the id of the disk, and a claim with `volumeName: back`:

```yaml
apiVersion: v1
kind: PersistentVolume
metadata: {name: back}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ovirt
  csi: {driver: csi.ovirt.org, volumeHandle: <id of the disk>, fsType: ext4}
```

With `persistentVolumeReclaimPolicy: Delete` the disk goes when the claim is deleted.

To keep the backups somewhere else, copy the directory. The service needs its files, its database and
`secret.key` together.

## Snapshots of the nodes

**Do not make snapshots of the VMs of the clusters**, and leave these VMs out of backup software that
makes snapshots of VMs. The engine does not detach a disk that is in a snapshot. With the disk of a
persistent volume in one:

- the volume cannot move to another node, and a pod that needs it there does not start;
- ovirt-autoscaling does not delete the VM, so the node stays in its deletion. It tries again until
  the snapshot is gone.

No data is lost. To go on, delete the snapshots of the VM in WebAdmin (Compute → Virtual Machines →
the VM → Snapshots); the rest happens by itself.

The control plane VM of a thin cluster has such a disk always: with a snapshot it cannot be replaced or upgraded.

A snapshot of a node is no backup of the cluster either: nodes are replaced, not restored.

## Events

What happens to the clusters is in the events of the engine too, in WebAdmin under Events, with the
origin `ovirt-k8s-service` and the VM or the oVirt cluster it is about:

| Severity | Events |
|---|---|
| normal | a cluster or a node group is created, changed, scaled, ready, deleted; the control plane is upgraded; a backup is restored; a user makes or deletes a backup; a node is ready or deleted; a persistent volume is created, expanded or deleted; a kubeconfig is issued; a change of the catalog of the versions. With the name of the user who asked for it |
| warning | the API of a cluster does not answer; its floating IP is gone; the control plane VM is gone and another one goes on with its data; one of several control plane VMs is replaced; a node is not ready any more, did not start in time or was deleted without being empty; a node group has too few nodes; the cluster-autoscaler of a cluster does not run; a persistent volume cannot be detached from a VM; a cluster cannot be backed up; a user has asked for a restore |
| error | the creation of a cluster has failed |
| alert | a second machine has asked for the configuration of a node |

Events wait in the database while the engine does not answer, for up to a week. The engine shows the
time it got them; one that comes late has its own time in the text. The user of the service needs the
permit "Inject external events"; SuperUser has it.

## Monitoring

`GET /metrics` has metrics for Prometheus: the state, the nodes and the backups of the clusters, and the
requests to the engine and the other services. [docs/monitoring.md](docs/monitoring.md) lists them, with
rules for alerts. It is open unless `metrics-token` is set.

## Configuration

`/etc/ovirt-k8s-service/ovirt-k8s-service.conf` and `conf.d/*.conf`; a variable
`OVIRT_K8S_SERVICE__<SECTION>__<KEY>` overrides an option. On the host of the engine the addresses
and certificate authorities need no settings: they come from `/run/ovirt-k8s-service/auto.conf`,
written at every start.

| Section | Key | Default | |
|---|---|---|---|
| `API` | `host`, `port` | `127.0.0.1`, `8096` | where the API listens, behind the engine's Apache at `/ovirt-k8s-service-api/` |
| | `public-url` | `https://<host of the engine>/ovirt-k8s-service-api` | the address for the users and for ovirt-autoscaling |
| | `public-ca-file` | `/etc/pki/ovirt-engine/apache-ca.pem` | its certificate authorities |
| | `metrics-token` | | `GET /metrics` asks for this bearer token; without it that is open |
| `CLUSTERS` | `host`, `port` | all addresses, `9443` | where the service listens for [the clusters](#connection-with-the-clusters) |
| `AUTH` | `admin-role-id` | `00000000-0000-0000-0000-000000000001` | the role of the engine a user must have: SuperUser |
| | `admin-role-scope` | `system` | `system`: on the whole system; `any`: on any object |
| | `token-cache-seconds` | `60` | how long a user is let in without asking the engine again, 0..3600 |
| `DATABASE` | `url` | | `postgresql://<user>:<password>@<host>/<database>`, required |
| | `schema` | `ovirt_k8s_service` | |
| | `secret-key-file` | `/etc/pki/ovirt-k8s-service/keys/secret.key` | mode `0600`, owned by the user of the service |
| `ENGINE` | `url` | | `https://<host>/ovirt-engine` |
| | `ca-file` | | certificate authorities of the engine, ovirt-autoscaling and ovirt-provider-ovn, e.g. `/etc/pki/ovirt-engine/ca.pem`; the ones of the system are trusted anyway |
| | `username`, `password` | | an account of the engine, `<user>@<profile>`, used for ovirt-autoscaling as well |
| | `password-file` | | instead of `password`: a file with it in the first line |
| `AUTOSCALING` | `url` | | the address of ovirt-autoscaling before `/v2`; 2.4.0 or later |
| | `cluster-configuration-profile-id` | | the cluster configuration profile for the groups, made for this service |
| | `notification-ca-file` | `/run/ovirt-autoscaling/ca.pem` | the certificate authorities of `public-url` for the messages of ovirt-autoscaling: a file in its container |
| `PROVIDER_OVN` | `keystone-url` | | the identity service of ovirt-provider-ovn, `https://<host>:35357/v2.0`; its `octavia-port` must not be 0 |
| | `username`, `password` or `password-file` | the ones of `ENGINE` | an account that may change the networks |
| `NODES` | `drain-timeout` | `900` | seconds the pods of a worker that leaves have for moving; then it is deleted anyway |
| | `thin-cluster-max` | `10` | how many workers a [thin cluster](#thin-clusters) can have, 1..1000 |
| `CLUSTER_AUTOSCALER` | `scale-down-after` | `600` | seconds a node must have been hardly used before it is removed, 60..86400 |
| | `program` | `/usr/libexec/ovirt-k8s-service/cluster-autoscaler` | |
| `BACKUPS` | `directory` | `/var/lib/ovirt-k8s-service/backups` | see [below](#another-directory-for-the-backups) for another one |
| | `every` | `21600` | seconds between two backups of a cluster, 600..604800; 0: none |
| | `keep` | `12` | how many of each cluster are kept, 1..1000 |
| `VOLUMES` | `storage-domains` | | the storage domains of the engine for the persistent volumes of the clusters, separated by commas; without them no volumes can be made. See [Persistent volumes](#persistent-volumes) |
| | `driver-image` | `ghcr.io/ride7thus/ovirt-csi-driver:0.2.0`, by its digest | the container image of ovirt-csi-driver |
| `LOGGING` | `level` | `info` | `debug`, `info`, `warn` or `error`; the log is JSON lines |

The service starts without its neighbours; `GET /v1/info` tells which of them it can use.

#### Another directory for the backups

It must belong to the user `ovirt-k8s-service` (mode `0700`), and the unit must let the service write there:

- the package `ovirt-k8s-service`: `systemctl edit ovirt-k8s-service` with `ReadWritePaths=<directory>` in `[Service]`;
- `-podman`: a file in `/etc/containers/systemd/ovirt-k8s-service.container.d/` with `Volume=<directory>:<directory>:z`
  in `[Container]`, then `systemctl daemon-reload`;
- `-docker`: mount the file system at `/var/lib/ovirt-k8s-service/backups` instead.

## License

GNU General Public License, version 2 or (at your option) any later version
(`GPL-2.0-or-later`, [LICENSE](LICENSE)).
