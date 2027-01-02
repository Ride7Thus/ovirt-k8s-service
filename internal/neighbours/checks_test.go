package neighbours_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

func TestCheckCluster(t *testing.T) {
	w := start(t, nil)
	network := func(name, cidr string) (string, uuid.UUID) {
		n, s := w.ovn.AddNetwork(name, cidr)
		return n, uuid.MustParse(s)
	}
	profile := func(name string) uuid.UUID { return uuid.MustParse(w.engine.AddVnicProfile(name, name)) }
	physical := map[string]any{"provider:physical_network": "public"}
	external, _ := network("internet", "203.0.113.0/24")
	w.ovn.Change(external, physical)
	second, _ := network("second", "198.51.100.0/24")
	w.ovn.Change(second, physical)
	private, _ := network("private", "192.0.2.0/24")
	_, nodes := network("nodes", "10.0.0.0/24")
	_, vip := network("vip", "10.0.1.0/24")
	_, alone := network("alone", "10.0.2.0/24")
	_, inside := network("inside", "10.0.3.0/24")
	_, far := network("far", "10.0.4.0/24")
	_, hidden := network("hidden", "10.0.5.0/24")
	w.ovn.AddRouter("r1", external, nodes.String(), vip.String())
	w.ovn.AddRouter("r2", "", inside.String())
	w.ovn.AddRouter("r3", external, far.String())
	w.ovn.AddRouter("r4", private, hidden.String())
	plain, bare := network("plain", "10.0.6.0/24")
	w.ovn.Change(plain, physical)
	profiles := map[uuid.UUID]uuid.UUID{
		nodes: profile("nodes"), alone: profile("alone"), inside: profile("inside"), far: profile("far"), hidden: profile("hidden"),
	}
	unknown := uuid.New()

	for name, c := range map[string]struct {
		change      func(*store.Cluster)
		field, text string
	}{
		"valid":               {func(*store.Cluster) {}, "", ""},
		"valid, another VIP":  {func(c *store.Cluster) { c.VipSubnetID = &vip }, "", ""},
		"the same VIP subnet": {func(c *store.Cluster) { c.VipSubnetID = &nodes }, "", ""},
		"no subnet":           {func(c *store.Cluster) { c.SubnetID = unknown }, "network.subnet_id", "does not exist"},
		"no profile":          {func(c *store.Cluster) { c.VnicProfileID = unknown }, "network.vnic_profile_id", "does not exist"},
		"no external network": {func(c *store.Cluster) { c.ExternalNetworkID = unknown }, "network.external_network_id", "does not exist"},
		"no VIP subnet":       {func(c *store.Cluster) { c.VipSubnetID = &unknown }, "network.vip_subnet_id", "does not exist"},
		"a profile of another network": {
			func(c *store.Cluster) { c.VnicProfileID = profiles[far] }, "network.vnic_profile_id", "is of the network far",
		},
		"a physical network": {func(c *store.Cluster) { c.SubnetID = bare }, "network.subnet_id", "is in a physical network"},
		"no router":          {func(c *store.Cluster) { c.SubnetID, c.VnicProfileID = alone, profiles[alone] }, "network.subnet_id", "has no router"},
		"a router without a gateway": {
			func(c *store.Cluster) { c.SubnetID, c.VnicProfileID = inside, profiles[inside] }, "network.external_network_id", "no gateway",
		},
		"a router to another network": {
			func(c *store.Cluster) { c.ExternalNetworkID = uuid.MustParse(second) }, "network.external_network_id", "no gateway",
		},
		"nobody reaches the external network": {
			func(c *store.Cluster) {
				c.SubnetID, c.VnicProfileID, c.ExternalNetworkID = hidden, profiles[hidden], uuid.MustParse(private)
			}, "network.external_network_id", "no physical network",
		},
		"a VIP behind another router": {func(c *store.Cluster) { c.VipSubnetID = &far }, "network.vip_subnet_id", "is not behind the router"},
		"pods in the nodes":           {func(c *store.Cluster) { c.PodCIDR = "10.0.0.0/16" }, "network.pod_cidr", "the subnet of the nodes, 10.0.0.0/24"},
		"services in the VIP": {
			func(c *store.Cluster) { c.VipSubnetID, c.ServiceCIDR = &vip, "10.0.1.0/24" }, "network.service_cidr", "the subnet of the load balancer",
		},
	} {
		row := &store.Cluster{
			SubnetID: nodes, VnicProfileID: profiles[nodes], ExternalNetworkID: uuid.MustParse(external),
			PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12",
		}
		c.change(row)
		err := w.CheckCluster(t.Context(), row)
		var fields validation.Errors
		switch {
		case c.field == "" && err == nil:
		case !errors.As(err, &fields) || len(fields) != 1 || fields[0].Field != c.field || !strings.Contains(fields[0].Message, c.text):
			t.Errorf("%s: %v", name, err)
		}
	}

	w.ovn.Fail("listPorts", fake.Status(http.StatusServiceUnavailable))
	err := w.CheckCluster(t.Context(), &store.Cluster{SubnetID: nodes, VnicProfileID: profiles[nodes], ExternalNetworkID: uuid.MustParse(external)})
	if text := clients.Describe(err); !strings.Contains(text, "answered 503") || strings.Contains(text, "127.0.0.1") {
		t.Errorf("a failure is not an answer: %v", err)
	}

	w.ovn.WithoutServiceProxy()
	err = w.CheckCluster(t.Context(), &store.Cluster{SubnetID: nodes, VnicProfileID: profiles[nodes], ExternalNetworkID: uuid.MustParse(external)})
	if err == nil || !strings.Contains(err.Error(), "ovirt-provider-ovn is too old") {
		t.Errorf("a provider without a service proxy: %v", err)
	}
}

func TestCheckTemplate(t *testing.T) {
	w := start(t, nil)
	var fields validation.Errors
	if err := w.CheckTemplate(t.Context(), uuid.New()); !errors.As(err, &fields) || fields[0].Field != "template_id" {
		t.Errorf("no template: %v", err)
	}
	if err := w.CheckTemplate(t.Context(), uuid.MustParse(w.engine.AddTemplate("ovks-1.37"))); err != nil {
		t.Error(err)
	}
}

func TestCheckDisk(t *testing.T) {
	w := start(t, nil)
	template := uuid.MustParse(w.engine.AddTemplate("ovks-1.37"))
	least := int32(fake.TemplateDisk >> 30)
	var fields validation.Errors
	if err := w.CheckDisk(t.Context(), "disk_size_gb", template, least-1); !errors.As(err, &fields) || fields[0].Field != "disk_size_gb" {
		t.Errorf("a disk smaller than the image: %v", err)
	}
	if err := w.CheckDisk(t.Context(), "disk_size_gb", template, least); err != nil {
		t.Error(err)
	}
}

func TestCheckRoom(t *testing.T) {
	w := start(t, nil)
	w.autoscaling.CPUMax, w.autoscaling.RAMMax = 16, 32
	fields := neighbours.MachineFields{CPU: "cpu", Memory: "memory_gb", Number: "scaling.max_size"}
	for _, c := range []struct {
		cpu, gigabytes, number int32
		field, message         string
	}{
		{4, 8, 4, "", ""},
		{17, 8, 1, "cpu", "at most 16"},
		{4, 33, 1, "memory_gb", "at most 32"},
		{4, 8, 5, "scaling.max_size", "at most 4"},
		{2, 16, 3, "scaling.max_size", "at most 2"},
	} {
		err := w.CheckRoom(t.Context(), fields, c.cpu, c.gigabytes, c.number)
		var errs validation.Errors
		if c.field == "" {
			if err != nil {
				t.Errorf("%+v: %v", c, err)
			}
		} else if !errors.As(err, &errs) || errs[0].Field != c.field || !strings.Contains(errs[0].Message, c.message) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
