package httpapi

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func TestLoadBalancers(t *testing.T) {
	t.Parallel()
	s := startService(t)
	cluster := s.db.AddCluster(t, "prod")
	path := clustersPath + "/" + cluster.ID.String() + "/load-balancers"
	if got := s.send(t, 200, get, path, ""); strings.TrimSpace(got) != "[]" {
		t.Error(got)
	}
	for _, status := range []openapi.LoadBalancerStatus{openapi.LoadBalancerStatusPENDING, openapi.LoadBalancerStatusACTIVE} {
		if err := s.db.SetLoadBalancers(t.Context(), cluster.ID, []openapi.LoadBalancer{{
			Namespace: "shop", Name: "edge", Status: status, Listeners: []openapi.LoadBalancerListener{}, Routes: []openapi.LoadBalancerRoute{},
			Rules: []openapi.LoadBalancerRule{}, Services: []openapi.LoadBalancerService{},
		}}); err != nil {
			t.Fatal(err)
		}
		contains(t, s.send(t, 200, get, path, ""), string(status))
	}
	contains(t, s.send(t, 404, get, clustersPath+"/"+uuid.NewString()+"/load-balancers", ""), "Cluster not found")
}
