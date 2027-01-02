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
	if err := cluster.Apply(ctx, addons.System); err == nil {
		t.Error("kube-proxy is changed before kubeadm has made it")
	}
	if err := cluster.Apply(ctx, addons.Access); err != nil {
		t.Fatal(err)
	}
	if output, err := c.Run(t, "kubeadm", "init", "phase", "addon", "all", "--config", c.Path("kubeadm.yaml"), "--kubeconfig", path); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	for range 2 {
		for _, manifest := range [][]byte{addons.System, addons.Network, addons.Access} {
			if err := cluster.Apply(ctx, manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	if output, err := user("get", "daemonsets,deployments", "-A", "-o", "name"); err != nil ||
		!strings.Contains(output, "daemonset.apps/cilium\n") || !strings.Contains(output, "deployment.apps/cilium-operator") {
		t.Errorf("%v: %s", err, output)
	}
	if output, err := user("get", "daemonsets,deployments", "-n", "kube-system", "-o", `jsonpath={range .items[*].spec.template.spec.containers[*]}{.image} {.imagePullPolicy} {.command[0]}{"\n"}{end}`); err != nil ||
		!strings.Contains(output, "ovks.internal/kube-proxy:node Never /usr/local/bin/kube-proxy\n") || !strings.Contains(output, "ovks.internal/coredns:node Never") {
		t.Errorf("%v: %s", err, output)
	}
	if output, err := user("get", "deployment", "coredns", "-n", "kube-system", "-o", "jsonpath={.spec.template.spec.affinity}"); err != nil ||
		!strings.Contains(output, "node-role.kubernetes.io/control-plane") || !strings.Contains(output, "podAntiAffinity") {
		t.Errorf("%v: %s", err, output)
	}
	if err := cluster.Apply(ctx, []byte("apiVersion: v1\nkind: Nonsense\nmetadata: {name: x}\n")); err == nil {
		t.Error("a kind that does not exist")
	}

	if ready, err := cluster.DNSReady(ctx); err != nil || ready {
		t.Errorf("CoreDNS without a node: %t %v", ready, err)
	}
	manifest, err := addons.Volumes{
		URL: "https://service.ovks.internal:9443/csi/v1/clusters/1", IP: "10.0.0.250", Host: "service.ovks.internal",
		CA: "-----BEGIN\n\"a: {b}\"\n", Driver: "registry.example.com/csi:1",
	}.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	class := func() string {
		output, err := user("get", "storageclasses", "-o", `jsonpath={range .items[*]}{.metadata.name} {.provisioner} {.metadata.annotations.storageclass\.kubernetes\.io/is-default-class}{"\n"}{end}`)
		if err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		return output
	}
	if err := cluster.InstallVolumes(ctx, manifest); err != nil {
		t.Fatal(err)
	}
	if got := class(); !strings.Contains(got, "ovirt csi.ovirt.org true\n") {
		t.Error(got)
	}
	// it belongs to the users now
	if output, err := user("delete", "storageclass", "ovirt"); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if err := cluster.InstallVolumes(ctx, manifest); err != nil {
		t.Fatal(err)
	}
	if got := class(); strings.Contains(got, "ovirt") {
		t.Errorf("the class is there again: %s", got)
	}
	if output, err := user("get", "configmap", "ovks-csi-ca", "-n", "kube-system", "-o", "jsonpath={.data}"); err != nil || !strings.Contains(output, `BEGIN\n\"a: {b}\"\n`) {
		t.Errorf("%v: %s", err, output)
	}
	if output, err := user("get", "daemonsets,deployments", "-n", "kube-system", "-l", "app in (ovks-csi-node, ovks-csi-controller)", "-o", `jsonpath={range .items[*].spec.template.spec.containers[*]}{.image} {.args}{"\n"}{end}`); err != nil ||
		strings.Count(output, "registry.example.com/csi:1 ") != 2 || !strings.Contains(output, "--ovks-url=https://service.ovks.internal:9443/csi/v1/clusters/1") {
		t.Errorf("%v: %s", err, output)
	}
	// no DNS server knows the service
	if output, err := user("get", "deployment", "ovks-csi-controller", "-n", "kube-system", "-o", "jsonpath={.spec.template.spec.hostAliases}"); err != nil ||
		output != `[{"hostnames":["service.ovks.internal"],"ip":"10.0.0.250"}]` {
		t.Errorf("%v: %s", err, output)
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
	for _, want := range []bool{true, false} {
		if changed, err := cluster.SetNames(ctx, []string{"ovks.internal"}); err != nil || changed != want {
			t.Errorf("the domain of OVN: changed %t, %v", changed, err)
		}
	}
	// CoreDNS is on the control plane; as soon as there is a worker it moves, once
	pod := func(name, on string) string {
		return `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"` + name + `","namespace":"kube-system","labels":{"k8s-app":"kube-dns"}},"spec":{"nodeName":"` + on +
			`","automountServiceAccountToken":false,"containers":[{"name":"c","image":"x"}]}}`
	}
	if output, err := user("create", "serviceaccount", "default", "-n", "kube-system"); err != nil && !strings.Contains(output, "exists") {
		t.Fatalf("%v: %s", err, output)
	}
	for _, name := range []string{"dns-1", "dns-2"} {
		if output, err := user("create", "-f", c.Write(t, "pod.json", pod(name, "prod-cp-1"))); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	master, worker := kube.Node{Name: "prod-cp-1", ControlPlane: true, Ready: true}, kube.Node{Name: "w1", Ready: true}
	for i, step := range []struct {
		nodes []kube.Node
		moves bool
	}{
		{[]kube.Node{master}, false}, {[]kube.Node{master, {Name: "w1"}}, false}, {[]kube.Node{master, worker}, true}, {[]kube.Node{master, worker}, false},
	} {
		if moved, err := cluster.MoveDNS(ctx, step.nodes); err != nil || moved != step.moves {
			t.Errorf("step %d: %t %v", i, moved, err)
		}
	}
	// what this service applies later leaves it alone
	if err := cluster.Apply(ctx, addons.System); err != nil {
		t.Fatal(err)
	}
	if output, err := user("get", "deployment", "coredns", "-n", "kube-system", "-o", "jsonpath={.spec.template.metadata.annotations}"); err != nil || !strings.Contains(output, "moved-at") {
		t.Errorf("%v: %s", err, output)
	}
}
