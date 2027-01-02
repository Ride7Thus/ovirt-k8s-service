// Package contracts has the OpenAPI contracts of the services this one calls, for the tests.
package contracts

import _ "embed"

// The contracts.
var (
	//go:embed autoscaling-v2.yaml
	Autoscaling []byte
	//go:embed identity-v2.yaml
	Identity []byte
	//go:embed load-balancer-v2.yaml
	LoadBalancer []byte
	//go:embed network-v2.yaml
	Network []byte
	// Balancing is what ovirt-loadbalancing-provider has beside the Octavia API: routes, certificates.
	//go:embed olb-v1.yaml
	Balancing []byte
	// ApplicationLoadBalancer is a draft of this service: the Octavia API of ovirt-loadbalancing-provider has no
	// application load balancers yet.
	//go:embed application-load-balancer.draft.yaml
	ApplicationLoadBalancer []byte
)
