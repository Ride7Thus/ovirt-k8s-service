package kube_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
)

// There is no kubelet: the test confirms the end of a pod in its place.
func TestKubernetes(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	cluster, err := kube.Connect(c.Server, c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	ctx, vm := t.Context(), uuid.New()
	root := func(args ...string) string {
		t.Helper()
		output, err := c.Root(t, args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, output)
		}
		return output
	}
	create := func(object string) {
		t.Helper()
		root("create", "-f", c.Write(t, "object.yaml", object))
	}
	create(`{apiVersion: v1, kind: Node, metadata: {name: worker, labels: {mine: "yes", old: "1"}}, spec: {providerID: "` + kube.ProviderID(vm) + `",
  taints: [{key: old, effect: NoExecute}, {key: foreign, effect: NoSchedule}]}}`)
	node := func() kube.Node {
		t.Helper()
		nodes, err := cluster.Nodes(ctx)
		if err != nil || len(nodes) != 1 || nodes[0].VM != vm || nodes[0].ControlPlane {
			t.Fatalf("%v %+v", err, nodes)
		}
		return nodes[0]
	}
	look := func(path string) string {
		t.Helper()
		return root("get", "node", "worker", "-o", "jsonpath={"+path+"}")
	}

	want := kube.NodeSettings{
		Labels: map[string]string{"pool": "db"}, RetiredLabels: []string{"old", "never"},
		Taints:        []openapi.Taint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}},
		RetiredTaints: []openapi.Taint{{Key: "old", Effect: "NoExecute"}},
	}
	before := node()
	if err := cluster.SetNode(ctx, before, want); err != nil {
		t.Fatal(err)
	}
	if labels := look(".metadata.labels"); !strings.Contains(labels, `"pool":"db"`) || !strings.Contains(labels, `"mine":"yes"`) || strings.Contains(labels, "old") {
		t.Error(labels)
	}
	if taints := look(".spec.taints[*].key"); !strings.Contains(taints, "dedicated") || !strings.Contains(taints, "foreign") || strings.Contains(taints, "old") {
		t.Error(taints)
	}
	version := look(".metadata.resourceVersion")
	if err := cluster.SetNode(ctx, node(), want); err != nil || look(".metadata.resourceVersion") != version {
		t.Errorf("a change without a difference: %v", err)
	}
	if err := cluster.SetNode(ctx, before, want); err == nil {
		t.Error("the taints somebody has changed meanwhile are overwritten")
	}

	create("{apiVersion: v1, kind: ServiceAccount, metadata: {name: default, namespace: default}}")
	pod := func(name, metadata, phase string) {
		t.Helper()
		create(`{apiVersion: v1, kind: Pod, metadata: {name: ` + name + `, namespace: default, labels: {app: ` + name + `}` + metadata + `},
  spec: {nodeName: worker, automountServiceAccountToken: false, containers: [{name: c, image: x}]}}`)
		root("patch", "pod", name, "--subresource=status", "--type=merge", "-p", `{"status":{"phase":"`+phase+`","conditions":[{"type":"Ready","status":"True"}]}}`)
	}
	pod("web", "", "Running")
	pod("db", "", "Running")
	pod("agent", `, ownerReferences: [{apiVersion: apps/v1, kind: DaemonSet, name: agent, uid: x, controller: true}]`, "Running")
	pod("static", `, annotations: {kubernetes.io/config.mirror: x}`, "Running")
	pod("job", "", "Succeeded")
	// nobody counts the healthy pods here: the API says to come back in 10 seconds
	create("{apiVersion: policy/v1, kind: PodDisruptionBudget, metadata: {name: db, namespace: default}, spec: {minAvailable: 1, selector: {matchLabels: {app: db}}}}")
	drain := func(want ...string) {
		t.Helper()
		start := time.Now()
		left, err := cluster.Drain(ctx, node())
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("it waits itself: %s", took)
		}
		slices.Sort(left)
		if err != nil || !slices.Equal(left, want) {
			t.Errorf("%v: %v are left, not %v", err, left, want)
		}
	}
	drain("default/db", "default/web")
	if look(".spec.unschedulable") != "true" {
		t.Error("pods still come")
	}
	leaving := func(name string) bool {
		return root("get", "pod", name, "-o", "jsonpath={.metadata.deletionTimestamp}") != ""
	}
	if !leaving("web") || leaving("db") || leaving("agent") || leaving("static") || leaving("job") {
		t.Error("the wrong pods were asked to leave")
	}
	root("delete", "pod", "web", "--force", "--grace-period=0")
	root("patch", "pdb", "db", "--subresource=status", "--type=merge", "-p",
		`{"status":{"observedGeneration":1,"disruptionsAllowed":0,"currentHealthy":1,"desiredHealthy":1,"expectedPods":1}}`)
	drain("default/db")
	if leaving("db") {
		t.Error("the budget is not kept")
	}
	root("delete", "pdb", "db")
	drain("default/db")
	if !leaving("db") {
		t.Error("nothing holds it any more")
	}
	root("delete", "pod", "db", "--force", "--grace-period=0")
	drain()

	// the VM of another one has died with a volume
	remove := func(want bool) {
		t.Helper()
		if removed, err := cluster.RemoveDeadNode(ctx, "dead"); err != nil || removed != want {
			t.Fatalf("%v, removed: %t", err, removed)
		}
	}
	taints := func() string {
		return root("get", "node", "dead", "-o", "jsonpath={range .spec.taints[*]}{.key}={.value}:{.effect} {end}")
	}
	dead := func() {
		create(`{apiVersion: v1, kind: Node, metadata: {name: dead}, spec: {taints: [{key: foreign, effect: NoSchedule}]}}`)
		create(`{apiVersion: storage.k8s.io/v1, kind: VolumeAttachment, metadata: {name: data}, spec: {attacher: x, nodeName: dead, source: {persistentVolumeName: data}}}`)
	}
	dead()
	remove(false)
	remove(false)
	if got := taints(); !strings.Contains(got, "foreign=:NoSchedule") || strings.Count(got, "node.kubernetes.io/out-of-service=nodeshutdown:NoExecute") != 1 {
		t.Errorf("taints: %s", got)
	}
	root("delete", "volumeattachment", "data")
	remove(true)
	remove(true)
	dead()
	root("patch", "node", "dead", "--type=merge", "-p",
		`{"spec":{"taints":[{"key":"node.kubernetes.io/out-of-service","effect":"NoExecute","timeAdded":"2026-01-01T00:00:00Z"}]}}`)
	remove(true)
	if nodes, err := cluster.Nodes(ctx); err != nil || len(nodes) != 1 {
		t.Errorf("a volume that is stuck holds the node for ever: %v %+v", err, nodes)
	}

	create(`{apiVersion: v1, kind: ServiceAccount, metadata: {name: default, namespace: kube-system}}`)
	of := func(name, node string) {
		create(`{apiVersion: v1, kind: Pod, metadata: {name: ` + name + `, namespace: kube-system}, spec: {nodeName: ` + node + `, containers: [{name: x, image: x}]}}`)
	}
	of("etcd-lost", "lost")
	of("etcd-worker", "worker")
	for range 2 {
		if err := cluster.ForgetPods(ctx, "lost"); err != nil {
			t.Error(err)
		}
	}
	if got := root("get", "pods", "-n", "kube-system", "-o", "name"); strings.Contains(got, "etcd-lost") || !strings.Contains(got, "etcd-worker") {
		t.Errorf("the pods that are left: %s", got)
	}
	for range 2 {
		if err := cluster.DeleteNode(ctx, "worker"); err != nil {
			t.Error(err)
		}
	}
	if nodes, err := cluster.Nodes(ctx); err != nil || len(nodes) > 0 {
		t.Errorf("%v %+v", err, nodes)
	}
}

// The next control plane nodes get their version from what kubeadm keeps in the cluster.
func TestKubernetesSetVersion(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	cluster, err := kube.Connect(c.Server, c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.SetVersion(t.Context(), "1.38.1"); err == nil {
		t.Error("there is no configuration yet")
	}
	const before = "apiServer: {}\nkind: ClusterConfiguration\nkubernetesVersion: v1.37.4\nnetworking:\n  dnsDomain: cluster.local\n"
	if output, err := c.Root(t, "create", "configmap", "kubeadm-config", "-n", "kube-system", "--from-literal=ClusterConfiguration="+before); err != nil {
		t.Fatal(output)
	}
	for range 2 {
		if err := cluster.SetVersion(t.Context(), "1.38.1"); err != nil {
			t.Fatal(err)
		}
		after, err := c.Root(t, "get", "configmap", "kubeadm-config", "-n", "kube-system", "-o", "jsonpath={.data.ClusterConfiguration}")
		if want := strings.Replace(before, "1.37.4", "1.38.1", 1); err != nil || strings.TrimSpace(after) != strings.TrimSpace(want) {
			t.Errorf("%v\n%s", err, after)
		}
	}
}
