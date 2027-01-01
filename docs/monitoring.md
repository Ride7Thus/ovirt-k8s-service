# Monitoring

The service reports at two addresses:

- `GET /healthz`: 200 while the service answers. For probes.
- `GET /metrics`: metrics in the text format of Prometheus, about the service and its clusters.

What happens inside a cluster, such as the load of its nodes and pods, is not here: that is for a
Prometheus in the cluster.

## Scraping

On the host of the engine, or on the VM of the service:

```yaml
scrape_configs:
  - job_name: ovirt-k8s-service        # the alert rules expect this name
    static_configs:
      - targets: ["127.0.0.1:8096"]
```

From elsewhere, through the Apache:

```yaml
scrape_configs:
  - job_name: ovirt-k8s-service
    scheme: https
    metrics_path: /ovirt-k8s-service-api/metrics
    tls_config:
      ca_file: /etc/prometheus/engine-ca.pem
    authorization:                     # only with [API] metrics-token
      credentials_file: /etc/prometheus/ovirt-k8s-service.token
    static_configs:
      - targets: ["engine.example.com:443"]
```

### Access

By default `/metrics` is open, like `/healthz`: everybody who reaches the service can read the names,
versions and sizes of the clusters and their node groups. To close it, set a token of your own and
restart the service:

```ini
# /etc/ovirt-k8s-service/conf.d/40-metrics.conf, root:ovirt-k8s-service, mode 0640
[API]
metrics-token = <a long random string>
```

Then a request needs `Authorization: Bearer <token>`. The token opens nothing else, and a token of the
engine does not open `/metrics`.

## Metrics

All names start with `ovirt_k8s_service_`, left out here.

### Clusters

They come from the database at every scrape, so each instance of the service tells the same. The label
`cluster` is the name of the cluster. While the API of a cluster does not answer, its nodes keep the state
they had last, and `cluster_health_issues` tells that something is wrong.

| Metric | Labels | |
|---|---|---|
| `database_up` | | 1 when the database has answered. With 0 the others of this table are absent |
| `controller_active` | | 1 when an instance of the service, this one or another, works on the clusters |
| `cluster_info` | `cluster`, `id`, `version`, `os` | always 1; the version and the system of the control plane |
| `cluster_status` | `cluster`, `status` | 1 for the status it has: `CREATING`, `ACTIVE`, `UPDATING`, `DELETING` or `FAILED` |
| `cluster_health_issues` | `cluster` | how many issues its health has; the API and the UI tell which |
| `cluster_updating_since_timestamp_seconds` | `cluster` | when the upgrade or the restore under way was asked for; absent without one |
| `control_plane_nodes_ready` | `cluster` | |
| `node_group_status` | `cluster`, `node_group`, `status` | 1 for the status it has: the ones of a cluster, or `DEGRADED` |
| `node_group_nodes_desired`, `_max`, `_ready` | `cluster`, `node_group` | nodes the group is to have, may have, and has ready |
| `cluster_last_backup_timestamp_seconds` | `cluster` | when its newest backup was finished; absent without one |
| `cluster_volumes`, `cluster_volumes_bytes` | `cluster` | its persistent volumes and their size together |

### Service

These count from the start of the instance.

| Metric | Type | Labels | |
|---|---|---|---|
| `build_info` | gauge | `version`, `commit` | always 1 |
| `start_time_seconds` | gauge | | when the service started |
| `request_duration_seconds` | histogram | `service` | requests to `engine`, `autoscaling` and `provider-ovn` |
| `request_errors_total` | counter | `service`, `reason` | the ones that failed: the HTTP status, or `unanswered`. 404 is not counted: the service asks for things that may be gone |
| `pass_duration_seconds` | histogram | | how long the controller looks at one cluster |
| `pass_errors_total` | counter | | looks at a cluster that ended with an error. They are repeated, so single ones do no harm |
| `api_request_duration_seconds` | histogram | `method`, `code` | requests to the API of the service |

`go_*` and `process_*` are the usual ones of a Go program.

## Alerts

[monitoring/alerts.yml](monitoring/alerts.yml) has rules to start from. The ones for the backups
suit the default of a backup every 6 hours: change them together with `[BACKUPS] every`, and leave them
out when that is 0.
