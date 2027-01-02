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
	// ApplicationLoadBalancer is a draft of this service, until ovirt-loadbalancing-provider has a contract.
	//go:embed application-load-balancer.draft.yaml
	ApplicationLoadBalancer []byte
)
