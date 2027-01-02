# Contracts of the neighbours

Copies of the OpenAPI contracts of the services oVKS calls; do not edit them. `SOURCES` tells the
commits they come from, `make contracts-sync` renews them.

- `autoscaling-v2.yaml`: [ovirt-autoscaling](https://github.com/Ride7Thus/ovirt-autoscaling).
  The client in `internal/clients/autoscaling` is generated from it.
- `identity-v2.yaml`, `network-v2.yaml`, `load-balancer-v2.yaml`:
  [ovirt-provider-ovn](https://github.com/Ride7Thus/ovirt-provider-ovn).
- `olb-v1.yaml`: [ovirt-loadbalancing-provider](https://github.com/Ride7Thus/ovirt-loadbalancing-provider), still a draft
  there.
- `application-load-balancer.draft.yaml` is no copy: it is what oVKS expects of the Octavia API of that service,
  `load-balancer-v2.yaml`, which has no application load balancers yet. It goes when they are there.

The fakes in `internal/fake` check every request and answer against them.
