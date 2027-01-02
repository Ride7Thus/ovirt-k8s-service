# Application load balancers

**Not usable yet.** This needs the application load balancers of
[ovirt-loadbalancing-provider](https://github.com/Ride7Thus/ovirt-loadbalancing-provider), which do not exist so far. The
code follows the draft of their contract and is off as long as `[ALB] url` is empty.

With it, a `Gateway` of the class `ovirt-alb` in a cluster gets a load balancer of its own. It stands outside of the
cluster, ends HTTPS and sends each request to the service the `HTTPRoute` objects name.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: edge
  namespace: shop
spec:
  gatewayClassName: ovirt-alb
  listeners:
    - name: https
      protocol: HTTPS
      port: 443
      tls:
        certificateRefs:
          - name: shop-tls
```

The service installs the kinds `GatewayClass`, `Gateway` and `HTTPRoute` in every cluster, unless somebody else has
installed the Gateway API there already. It reads the objects itself, over the link to the control plane: nothing runs in
the cluster, and no account of oVirt gets into it.

## What becomes of the objects

| In the cluster | In oVirt |
|---|---|
| `Gateway` | a load balancer and a floating IP |
| `Gateway` with the annotation `k8s-service.ovirt.org/internal: "true"` | a load balancer without a floating IP |
| ... with the annotation `k8s-service.ovirt.org/allowed-cidrs: "203.0.113.0/24, 198.51.100.7"` | only these IPv4 networks and addresses may connect. When the list cannot be read, no port is opened, the open ones stay as they are, and the status says so |
| listeners | a listener for each port; the certificates of one port are told apart by the host name |
| the `Secret` of a listener | a certificate, renewed when the secret changes |
| `Service` of a route | a pool with the worker nodes; without workers, the control plane nodes |

Everybody sees the load balancers and certificates in ovirt-loadbalancing-provider, but only this service can change them
there. When its account in the engine was deleted and made again, that is another user: the administrator of
ovirt-loadbalancing-provider has to release them, and the next start of this service takes them over.

How it is, is in the status of the `Gateway` and the `HTTPRoute`, in `GET /v1/clusters/{cluster_id}/load-balancers` and in
the UI. A change in the cluster is seen within about a minute.

## Limits

- A `Service` has to be of the type `NodePort` or `LoadBalancer`: the load balancer reaches the pods through the nodes.
  With `externalTrafficPolicy: Local` only the nodes with a pod get requests.
- Of a match: host name, path (`Exact`, `PathPrefix`), method and headers (`Exact`).
- Of the filters: `RequestHeaderModifier` and `RequestRedirect`. `X-Forwarded-For`, `-Proto` and `-Port` are set by the
  load balancer and cannot be changed. A route with anything else is refused as a whole, with the reason in its status.
- Secrets and services have to be in the namespace of the object that names them; there is no `ReferenceGrant`.
- `allowedRoutes` with a selector lets no route in.
- `Ingress` is not read.
