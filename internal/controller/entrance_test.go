package controller

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/link"
)

// The network may lose the way to the service behind the back of a cluster.
func TestEntranceComesBack(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	w.forget()
	w.ovn.Change(w.network, map[string]any{"ovn_service_proxy_enabled": false, "ovn_service_proxy_ip": nil, "ovn_service_proxy_port": nil})
	c := w.controller(t)
	if err := w.pass(t, c, id); err != nil {
		t.Fatal(err)
	}
	if got := w.changes(); !slices.Equal(got, []string{"updateNetwork"}) {
		t.Errorf("the changes are %v", got)
	}
	if got := w.db.Events(t, id); got[len(got)-1] != "ServiceProxyEnabled" {
		t.Errorf("events %v", got)
	}
	w.quiet(t, id)
}

func TestSilent(t *testing.T) {
	if got := silent(fmt.Errorf("Get: %w", errors.Join(link.ErrNone))); !strings.Contains(got, "[SERVICE_PROXY]") {
		t.Error(got)
	}
	if got := silent(io.EOF); got != "The API of the cluster does not answer" {
		t.Error(got)
	}
}

func TestNoEntrance(t *testing.T) {
	t.Parallel()
	w := start(t)
	for _, c := range []struct {
		name   string
		change func()
		want   string
	}{
		{"no-ipv4", func() { w.ovn.Change(w.network, map[string]any{"ovn_service_proxy_enabled": true}) }, "needs a subnet with IPv4"},
		{"physical", func() { w.ovn.Change(w.network, map[string]any{"provider:physical_network": "public"}) }, "is a physical one"},
		{"old", w.ovn.WithoutServiceProxy, "ovirt-provider-ovn is too old"},
	} {
		c.change()
		name := c.name
		id := w.cluster(t, name)
		controller := w.controller(t)
		for range 3 {
			_ = w.pass(t, controller, id)
		}
		steps, err := w.db.ClusterSteps(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		var messages []string
		for _, s := range steps[id] {
			messages = append(messages, text(s.Message))
		}
		if !strings.Contains(strings.Join(messages, "\n"), c.want) {
			t.Errorf("%s: %q", name, messages)
		}
		if slices.Contains(w.changes(), "create_group") {
			t.Errorf("%s: there is a group", name)
		}
	}
}
