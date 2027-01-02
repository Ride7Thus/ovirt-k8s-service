package ovn_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func start(t *testing.T, timeout time.Duration) (*fake.OVN, *ovn.Client) {
	t.Helper()
	server := fake.NewOVN(t)
	web, err := clients.NewHTTP("", timeout)
	if err != nil {
		t.Fatal(err)
	}
	return server, ovn.New(server.Keystone(), fake.Username, fake.Password, web)
}

func balancer(subnet string) ovn.LoadBalancerCreate {
	return ovn.LoadBalancerCreate{
		Name: "prod-api", Tags: []string{"ovks-cluster=1", "other"}, VIPSubnetID: subnet,
		Listeners: []ovn.ListenerCreate{{
			Name: "api", Protocol: ovn.ProtocolTCP, ProtocolPort: 6443,
			DefaultPool: &ovn.PoolCreate{
				Name: "api", Protocol: ovn.ProtocolTCP, Algorithm: ovn.SourceIPPort,
				HealthMonitor: &ovn.HealthMonitorCreate{Type: ovn.ProtocolTCP, Delay: 5, Timeout: 3, MaxRetries: 2, MaxRetriesDown: 3},
			},
		}},
	}
}

func TestClusterNetwork(t *testing.T) {
	server, client := start(t, clients.Timeout)
	ctx := t.Context()
	external, _ := server.AddNetwork("external", "192.0.2.0/24")
	network, subnet := server.AddNetwork("k8s", "10.0.0.0/24")
	router := server.AddRouter("r1", external, subnet)

	if err := client.Check(ctx); err != nil {
		t.Fatal(err)
	}
	networks, err := client.Networks(ctx, ovn.Filter{"name": "k8s"})
	if err != nil || len(networks) != 1 || networks[0].ID != network {
		t.Fatalf("networks %+v, %v", networks, err)
	}
	if got, err := client.Network(ctx, network); err != nil || got.Name != "k8s" {
		t.Errorf("network %+v, %v", got, err)
	}
	if got, err := client.Subnet(ctx, subnet); err != nil || got.CIDR != "10.0.0.0/24" || got.NetworkID != network {
		t.Errorf("subnet %+v, %v", got, err)
	}
	ports, err := client.Ports(ctx, ovn.Filter{"network_id": network, "device_owner": ovn.RouterInterface})
	if err != nil || len(ports) != 1 || ports[0].DeviceID != router || ports[0].FixedIPs[0].SubnetID != subnet {
		t.Fatalf("ports %+v, %v", ports, err)
	}
	got, err := client.Router(ctx, router)
	if err != nil || got.ExternalGateway == nil || got.ExternalGateway.NetworkID != external {
		t.Errorf("router %+v, %v", got, err)
	}

	created, err := client.CreateLoadBalancer(ctx, balancer(subnet))
	if err != nil {
		t.Fatal(err)
	}
	if created.VIPAddress != "10.0.0.2" || len(created.Pools) != 1 || len(created.Listeners) != 1 {
		t.Errorf("load balancer %+v", created)
	}
	for tag, count := range map[string]int{"ovks-cluster=1": 1, "ovks-cluster=2": 0} {
		found, err := client.LoadBalancers(ctx, ovn.Filter{"tags": tag})
		if err != nil || len(found) != count {
			t.Errorf("load balancers with %s: %+v, %v", tag, found, err)
		}
	}
	address, err := client.CreateFloatingIP(ctx, ovn.FloatingIPCreate{
		FloatingNetworkID: external, PortID: created.VIPPortID, Description: "ovks 1",
	})
	if err != nil || address.PortID != created.VIPPortID {
		t.Fatalf("floating IP %+v, %v", address, err)
	}
	if _, err = client.CreateFloatingIP(ctx, ovn.FloatingIPCreate{
		FloatingNetworkID: external, PortID: created.VIPPortID,
	}); !clients.IsConflict(err) {
		t.Errorf("a second floating IP: %v", err)
	}

	if err := client.DeleteLoadBalancer(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.LoadBalancer(ctx, created.ID); !clients.IsNotFound(err) {
		t.Errorf("after the deletion: %v", err)
	}
	left, err := client.FloatingIPs(ctx, ovn.Filter{"description": "ovks 1"})
	if err != nil || len(left) != 1 || left[0].PortID != "" {
		t.Errorf("floating IPs %+v, %v", left, err)
	}
	if err := client.DeleteFloatingIP(ctx, address.ID); err != nil {
		t.Fatal(err)
	}
	if objects := server.Objects(); len(objects) != 0 {
		t.Errorf("left: %v", objects)
	}
}

func TestNames(t *testing.T) {
	server, client := start(t, clients.Timeout)
	id, subnet := server.AddNetwork("k8s", "10.0.0.0/24")
	network, err := client.Network(t.Context(), id)
	if err != nil || network.Domain != nil {
		t.Fatalf("a provider without names: %v %+v", err, network)
	}
	if network, err = client.SetDomain(t.Context(), network, "ovks.internal."); err != nil || network.Domain != nil {
		t.Errorf("it takes the domain: %v %+v", err, network)
	}
	server.ServeNames(false)
	if network, err = client.SetDomain(t.Context(), network, "ovks.internal."); err != nil || network.Domain == nil || *network.Domain != "ovks.internal." {
		t.Errorf("%v %+v", err, network)
	}
	balancer, err := client.CreateLoadBalancer(t.Context(), balancer(subnet))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.NamePort(t.Context(), balancer.VIPPortID, "prod-api"); err != nil || server.Names()["prod-api"] != "Octavia" {
		t.Errorf("%v %v", err, server.Names())
	}
	server.ServeNames(true)
	if err := client.NamePort(t.Context(), balancer.VIPPortID, "prod-api"); !clients.IsRefused(err) {
		t.Error(err)
	}
}

func TestServiceProxy(t *testing.T) {
	server, client := start(t, clients.Timeout)
	id, _ := server.AddNetwork("k8s", "10.0.0.0/24")
	network, err := client.Network(t.Context(), id)
	if err != nil || network.ServiceProxy == nil || *network.ServiceProxy || network.ServiceIP != "" || network.ServicePort != 0 {
		t.Fatalf("%v %+v", err, network)
	}
	network, err = client.EnableServiceProxy(t.Context(), network)
	if err != nil || !*network.ServiceProxy || network.ServiceIP != "10.0.0.250" || network.ServicePort != 9443 || network.Name != "k8s" {
		t.Errorf("%v %+v", err, network)
	}
	server.WithoutServiceProxy()
	if network, err = client.Network(t.Context(), id); err != nil || network.ServiceProxy != nil {
		t.Errorf("a provider without it: %v %+v", err, network)
	}
}

func TestSecurityGroups(t *testing.T) {
	server, client := start(t, clients.Timeout)
	ctx := t.Context()
	external, _ := server.AddNetwork("external", "192.0.2.0/24")
	server.Change(external, map[string]any{"provider:physical_network": "physnet1", "provider:network_type": "flat"})
	if got, err := client.Network(ctx, external); err != nil || got.Physical != "physnet1" || got.PortSecurity {
		t.Errorf("network %+v, %v", got, err)
	}

	nodes, err := client.CreateSecurityGroup(ctx, ovn.SecurityGroupCreate{Name: "ovks-1", Description: "ovks 1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []ovn.SecurityGroupRule{
		{SecurityGroupID: nodes.ID, Direction: ovn.Ingress, RemoteGroupID: nodes.ID},
		{SecurityGroupID: nodes.ID, Direction: ovn.Ingress, Protocol: "tcp", PortMin: 6443, PortMax: 6443},
	} {
		if created, err := client.CreateSecurityGroupRule(ctx, rule); err != nil || created.ID == "" || created.PortMin != rule.PortMin {
			t.Errorf("rule %+v, %v", created, err)
		}
	}
	found, err := client.SecurityGroups(ctx, ovn.Filter{"name": "ovks-1"})
	if err != nil || len(found) != 1 || found[0].Description != "ovks 1" || len(found[0].Rules) != 4 {
		t.Fatalf("security groups %+v, %v", found, err)
	}
	if rule := found[0].Rules[2]; rule.RemoteGroupID != nodes.ID || rule.EtherType != "IPv4" || rule.Protocol != "" {
		t.Errorf("rule %+v", rule)
	}
	if err := client.DeleteSecurityGroup(ctx, nodes.ID); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteSecurityGroup(ctx, nodes.ID); !clients.IsNotFound(err) {
		t.Errorf("deleted twice: %v", err)
	}
	if objects := server.Objects(); len(objects) != 0 {
		t.Errorf("left: %v", objects)
	}
}

func TestExpiredToken(t *testing.T) {
	server, client := start(t, clients.Timeout)
	_, subnet := server.AddNetwork("k8s", "10.0.0.0/24")
	if err := client.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	server.ExpireTokens()
	server.Forget()
	if _, err := client.CreateLoadBalancer(t.Context(), balancer(subnet)); err != nil {
		t.Fatal(err)
	}
	if got := server.Changes(); !slices.Equal(got, []string{"createLoadBalancer", "createToken", "createLoadBalancer"}) {
		t.Errorf("calls: %v", got)
	}
	if objects := server.Objects(); len(objects) != 4 {
		t.Errorf("objects: %v", objects)
	}
}

// A token that is refused again is an error, not a loop.
func TestRefusedAgain(t *testing.T) {
	server, client := start(t, clients.Timeout)
	server.Fail("listProviders", fake.Status(http.StatusForbidden), fake.Status(http.StatusForbidden))
	if err := client.Check(t.Context()); !clients.IsForbidden(err) {
		t.Errorf("got %v", err)
	}
	if calls := len(server.Calls()); calls != 4 {
		t.Errorf("%d calls", calls)
	}
}

func TestFailures(t *testing.T) {
	tests := map[string]struct {
		fault   fake.Fault
		created bool
	}{
		"refused":                      {fake.Status(http.StatusServiceUnavailable), false},
		"failed after the creation":    {fake.Status(http.StatusInternalServerError).After(), true},
		"no answer":                    {fake.Hang(), false},
		"no answer after the creation": {fake.Hang().After(), true},
		"cut":                          {fake.Cut(), false},
		"cut after the creation":       {fake.Cut().After(), true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server, client := start(t, 300*time.Millisecond)
			_, subnet := server.AddNetwork("k8s", "10.0.0.0/24")
			server.Fail("createLoadBalancer", test.fault)
			_, err := client.CreateLoadBalancer(t.Context(), balancer(subnet))
			if !clients.OutcomeUnknown(err) {
				t.Errorf("got %v", err)
			}
			// sent once, whatever happened
			if got := server.Changes(); !slices.Equal(got, []string{"createToken", "createLoadBalancer"}) {
				t.Errorf("calls: %v", got)
			}
			found, err := client.LoadBalancers(t.Context(), ovn.Filter{"tags": "ovks-cluster=1"})
			if err != nil || (len(found) == 1) != test.created {
				t.Errorf("found %+v, %v", found, err)
			}
		})
	}
}

func TestSignInFails(t *testing.T) {
	server := fake.NewOVN(t)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	client := ovn.New(server.Keystone(), fake.Username, secret.New("another"), web)
	if err := client.Check(t.Context()); err == nil || clients.OutcomeUnknown(err) {
		t.Errorf("a wrong password: %v", err)
	}
	client = ovn.New(server.Keystone(), fake.Username, fake.Password, web)
	server.Fail("createToken", fake.Status(http.StatusBadGateway))
	if _, err := client.Subnet(t.Context(), uuid.NewString()); err == nil || clients.IsNotFound(err) || clients.OutcomeUnknown(err) {
		t.Errorf("the sign-in fails: %v", err)
	}
}
