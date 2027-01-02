package controller

import (
	"net/http"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
)

func TestManaged(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	group := f.add(t, "web", 1)
	f.active(t, group.ID)
	all := func() bool {
		pages := f.autoscaling.Managed()
		for name, page := range pages {
			want := "Kubernetes /ovirt-k8s-service-ui/#/clusters/" + f.id.String()
			if name == "notification target" {
				want = "Kubernetes /ovirt-k8s-service-ui/#/clusters"
			}
			if page != want {
				t.Errorf("%s leads to %s", name, page)
			}
		}
		// two groups with their launch templates, and the target
		return len(pages) == 5
	}
	if !all() {
		t.Errorf("at first: %v", f.autoscaling.Managed())
	}

	// older ones, or released by the administrator
	f.autoscaling.Release()
	f.round(t)
	if n := len(f.autoscaling.Managed()); n != 0 {
		t.Errorf("%d are taken again although the service did not start", n)
	}
	f.c.begin()
	f.autoscaling.Fail("update_launch_template", fake.Status(http.StatusServiceUnavailable))
	_ = f.pass(t, f.c, f.id)
	f.until(t, "everything is managed again", func() bool { return len(f.autoscaling.Managed()) >= 4 })
	f.autoscaling.Forget()
	f.round(t)
	if got := f.autoscaling.Changes(); len(got) != 0 {
		t.Errorf("a pass without news changes %v", got)
	}
}
