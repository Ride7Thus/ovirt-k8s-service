# oVirt Kubernetes Service

ovirt-k8s-service (oVKS) creates Kubernetes clusters in oVirt and operates them, in the way of
AWS EKS: a cluster, its node groups and a kubeconfig. The VMs come from groups of
[ovirt-autoscaling](https://github.com/Ride7Thus/ovirt-autoscaling), the load balancer of the
Kubernetes API from [ovirt-provider-ovn](https://github.com/Ride7Thus/ovirt-provider-ovn).

**Status: early development.** The service starts and answers `/healthz`, `/metrics` and
`/v1/info`. The rest of the API is specified, but not implemented: it does not create clusters yet.

| Program | |
|---|---|
| `ovks-server` | the service, on the engine host |
| `ovks-node` | the node agent, in the image of the cluster VMs |

## Development

Everything runs in containers: the host needs only `make` and podman or docker.

```bash
make check                  # lint and tests, with PostgreSQL 12 and 18 and a Kubernetes API in containers
make generate               # Go code of the API contracts, after a change of one
make contracts-sync         # renew contracts/ from the checkouts of the neighbours in ..
make build                  # static binaries in dist/
make image                  # the service image
make rpm GOARCH=amd64       # RPMs for EL9 in dist/rpmbuild/RPMS/
```

The API is described in [api/openapi/ovks-v1.yaml](api/openapi/ovks-v1.yaml). The Go types and the
server interface are generated from it, and the service checks every request against it.

## Installation

Releases have RPMs for EL9 (x86_64 and aarch64) with `SHA256SUMS`, and the image
`ghcr.io/ride7thus/ovirt-k8s-service:<version>`.

```bash
dnf install ./ovirt-k8s-service-<version>-1.el9.x86_64.rpm
# the key of the secrets in the database
(umask 077; echo "1 $(openssl rand -base64 32)" > /etc/pki/ovirt-k8s-service/keys/secret.key)
chown ovirt-k8s-service: /etc/pki/ovirt-k8s-service/keys/secret.key
# [DATABASE] url
vi /etc/ovirt-k8s-service/ovirt-k8s-service.conf
systemctl enable --now ovirt-k8s-service
curl --cacert /etc/pki/ovirt-engine/ca.pem https://$(hostname -f)/ovirt-k8s-service-api/healthz
```

The service needs a PostgreSQL database, 12 or later, and creates its schema and tables there
itself. Several instances may share a database; the controller of one of them is active.

**Back up `/etc/pki/ovirt-k8s-service/keys/secret.key`** apart from the database: the private keys and tokens of the clusters are
encrypted with it (AES-256-GCM) and lost without it. To rotate, add a line with a higher number,
`2 <32 random bytes in base64>`: new secrets use it, the old ones still need the old line.

## Configuration

`/etc/ovirt-k8s-service/ovirt-k8s-service.conf` and `conf.d/*.conf`; a variable
`OVIRT_K8S_SERVICE__<SECTION>__<KEY>` overrides an option.

| Section | Key | Default | |
|---|---|---|---|
| `API` | `host`, `port` | `127.0.0.1`, `8096` | where the API listens, behind the engine's Apache at `/ovirt-k8s-service-api/` |
| | `public-url` | `https://<host of the engine>/ovirt-k8s-service-api` | the address for the nodes and for ovirt-autoscaling |
| | `public-ca-file` | `/etc/pki/ovirt-engine/apache-ca.pem` | its certificate authorities; the nodes trust no others |
| `DATABASE` | `url` | | `postgresql://<user>:<password>@<host>/<database>`, required |
| | `schema` | `ovirt_k8s_service` | |
| | `secret-key-file` | `/etc/pki/ovirt-k8s-service/keys/secret.key` | mode `0600`, owned by the user of the service |
| `ENGINE` | `url` | | `https://<host>/ovirt-engine` |
| | `ca-file` | | certificate authorities of the engine, ovirt-autoscaling and ovirt-provider-ovn, e.g. `/etc/pki/ovirt-engine/ca.pem`; the ones of the system are trusted anyway |
| | `username`, `password` | | an account of the engine, `<user>@<profile>`, used for the two others as well |
| `AUTOSCALING` | `url` | | the address of ovirt-autoscaling before `/v2`; 2.1.0 or later |
| | `cluster-configuration-profile-id` | | the cluster configuration profile for the groups, made for this service |
| | `notification-ca-file` | `/run/ovirt-autoscaling/ca.pem` | the certificate authorities of `public-url` for the messages of ovirt-autoscaling: a file in its container |
| `PROVIDER_OVN` | `keystone-url` | | the identity service of ovirt-provider-ovn, `https://<host>:35357/v2.0`; its `octavia-port` must not be 0 |
| `NODES` | `drain-timeout` | `900` | seconds the pods of a worker that leaves have for moving; then it is deleted anyway |
| `LOGGING` | `level` | `info` | `debug`, `info`, `warn` or `error`; the log is JSON lines |

The service starts without its neighbours; `GET /v1/info` tells which of them it can use.

## License

GNU General Public License, version 2 or (at your option) any later version
(`GPL-2.0-or-later`, [LICENSE](LICENSE)).
