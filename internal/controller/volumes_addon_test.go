package controller

import (
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
)

func (f *farm) drivers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.api.volumes...)
}

// A cluster gets the driver of the volumes when there are storage domains for them, and not on every pass.
func TestDriverOfTheVolumes(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.quiet(t, f.id)
	if got := f.drivers(); len(got) != 0 {
		t.Errorf("a driver without storage domains: %d", len(got))
	}
	f.settings.Volumes = config.Volumes{StorageDomains: []string{"data"}, DriverImage: "registry.example.com/csi:1"}
	f.restart(t)
	f.until(t, "the driver is there", func() bool { return len(f.drivers()) == 1 })
	got := f.drivers()[0]
	for _, want := range []string{"https://service.ovks.internal:9443/csi/v1/clusters/" + f.id.String(), `{ip: "10.0.0.250", hostnames: ["service.ovks.internal"]}`, "registry.example.com/csi:1", "BEGIN CERTIFICATE"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s", want)
		}
	}
	for range 3 {
		if err := f.pass(t, f.c, f.id); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.drivers()); n != 1 {
		t.Errorf("installed %d times", n)
	}
	// a control plane with another image: whatever it goes on with
	f.offer(t, "1.37", "1.37.5")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "the driver is there again", func() bool {
		return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE && len(f.drivers()) == 2
	})
	// another instance may have worked on the cluster meanwhile
	f.c.begin()
	f.until(t, "the driver is there once more", func() bool { return len(f.drivers()) == 3 })
}
