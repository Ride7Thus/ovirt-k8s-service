package controller

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
)

// named starts a farm with a provider that serves names.
func named(t *testing.T, prepare func(w *world)) *farm {
	t.Helper()
	w := start(t)
	w.settings.Domain = "ovks.internal"
	prepare(w)
	return newFarm(t, w)
}

func (f *farm) domain(t *testing.T) string {
	t.Helper()
	network, err := f.networks.Network(t.Context(), f.network)
	if err != nil {
		t.Fatal(err)
	}
	if network.Domain == nil {
		return "no DNS"
	}
	return *network.Domain
}

// knows are the domains CoreDNS has been told.
func (f *farm) knows() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.api.domains)
}

func TestNames(t *testing.T) {
	t.Parallel()
	f := named(t, func(w *world) { w.ovn.ServeNames(false) })
	if got := f.domain(t); got != "ovks.internal." {
		t.Error(got)
	}
	if got := text(f.row(t, f.id).InternalEndpoint); got != "https://prod-api.ovks.internal:6443" {
		t.Error(got)
	}
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	f.until(t, "every node has its name", func() bool {
		want := map[string]string{"prod-api": "Octavia"}
		nodes, err := f.db.Nodes(t.Context(), f.id)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			want[n.Name] = ovn.VMInterface
		}
		return len(want) == 4 && maps.Equal(f.ovn.Names(), want)
	})

	f.until(t, "CoreDNS knows the domain", func() bool { return slices.Equal(f.knows(), []string{"ovks.internal"}) })

	// whoever has the network may turn it off: no cluster needs it
	f.ovn.Change(f.network, map[string]any{"dns_domain": ""})
	f.round(t)
	if got := f.domain(t); got != "" || len(f.row(t, f.id).Issues) > 0 {
		t.Errorf("%q %+v", got, f.row(t, f.id).Issues)
	}
}

func TestNamesInTheDomainOfTheNetwork(t *testing.T) {
	t.Parallel()
	f := named(t, func(w *world) {
		w.ovn.ServeNames(false)
		w.ovn.Change(w.network, map[string]any{"dns_domain": "k8s.example.org."})
	})
	if got, endpoint := f.domain(t), text(f.row(t, f.id).InternalEndpoint); got != "k8s.example.org." || endpoint != "https://prod-api.k8s.example.org:6443" {
		t.Error(got, endpoint)
	}
}

// Without the DNS of OVN a cluster is as it was before there was one.
func TestWithoutNames(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(w *world){
		"the provider does not serve it": func(*world) {},
		"the provider refuses it":        func(w *world) { w.ovn.ServeNames(true) },
		"the provider refuses only the names": func(w *world) {
			w.ovn.ServeNames(true)
			w.ovn.Change(w.network, map[string]any{"dns_domain": "k8s.example.org."})
		},
		"the settings have no domain": func(w *world) {
			w.ovn.ServeNames(false)
			w.settings.Domain = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := named(t, prepare)
			g := f.add(t, "default", 1)
			f.active(t, g.ID)
			for range 3 {
				f.round(t)
			}
			if row := f.row(t, f.id); row.InternalEndpoint != nil || len(row.Issues) > 0 || len(f.ovn.Names()) > 0 {
				t.Errorf("%v %+v %v", text(row.InternalEndpoint), row.Issues, f.ovn.Names())
			}
			// the other VMs of a network with a domain may have names
			if got, refused := len(f.knows()), name == "the provider refuses only the names"; (got > 0) != refused {
				t.Errorf("CoreDNS knows %v", f.knows())
			}
			if n := strings.Count(f.logs.String(), "the nodes get no names"); n > 1 {
				t.Errorf("told %d times", n)
			}
		})
	}
}
