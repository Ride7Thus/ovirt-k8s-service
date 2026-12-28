package addons_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
)

// A real API takes the manifests, twice, and the users of the kubeconfigs get their rights.
func TestKubernetes(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	cluster, err := kube.Connect(c.Server, c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := cluster.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	config, _, err := c.Bundle.AdminKubeconfig("prod", c.Server, "admin@internal", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	path := c.Write(t, "user.conf", config.Reveal())
	user := func(arguments ...string) (string, error) {
		return c.Run(t, "kubectl", append([]string{"--kubeconfig", path}, arguments...)...)
	}
	if output, err := user("auth", "can-i", "delete", "nodes"); err == nil {
		t.Errorf("rights without the manifest: %s", output)
	}
	for range 2 {
		for _, manifest := range [][]byte{addons.Network, addons.Access} {
			if err := cluster.Apply(ctx, manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if output, err := user("get", "daemonsets,deployments", "-A", "-o", "name"); err != nil ||
		!strings.Contains(output, "daemonset.apps/cilium\n") || !strings.Contains(output, "deployment.apps/cilium-operator") {
		t.Errorf("%v: %s", err, output)
	}
	if err := cluster.Apply(ctx, []byte("apiVersion: v1\nkind: Nonsense\nmetadata: {name: x}\n")); err == nil {
		t.Error("a kind that does not exist")
	}

	if _, err := cluster.DNSReady(ctx); err == nil {
		t.Error("no CoreDNS, and no error")
	}
	vm := uuid.New()
	node := `{"apiVersion":"v1","kind":"Node","metadata":{"name":"prod-cp-1"},"spec":{"providerID":"` + kube.ProviderID(vm) + `"}}`
	if output, err := user("create", "-f", c.Write(t, "node.json", node)); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	nodes, err := cluster.Nodes(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].VM != vm || nodes[0].Name != "prod-cp-1" || nodes[0].Ready {
		t.Errorf("%v %+v", err, nodes)
	}
}
