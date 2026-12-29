package autoscaler

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// The real cluster-autoscaler with a real API: it adds a node to an empty node group for a pod
// without room, empties a node that is not needed any more and has it deleted. There is no kubelet
// and no scheduler: the test says what they would.
func TestKubernetesAutoscaler(t *testing.T) {
	path := os.Getenv("OVKS_TEST_AUTOSCALER")
	if path == "" {
		t.Skip("OVKS_TEST_AUTOSCALER is not set: run make test-kubernetes")
	}
	m := &memory{}
	cluster := m.addCluster("")
	c := kubetest.StartFor(t, m, cluster)
	m.clusters[0].Endpoint = &c.Server
	root := func(args ...string) string {
		t.Helper()
		output, err := c.Root(t, args...)
		if err != nil {
			t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, output)
		}
		return output
	}
	files := 0
	create := func(manifest string) {
		t.Helper()
		files++
		root("create", "-f", c.Write(t, fmt.Sprintf("%d.yaml", files), manifest))
	}
	addNode := func(name string, vm uuid.UUID, labels, cpu string) {
		t.Helper()
		create(fmt.Sprintf(`{apiVersion: v1, kind: Node, metadata: {name: %s, labels: {kubernetes.io/hostname: %[1]s, kubernetes.io/arch: amd64, kubernetes.io/os: linux%s}}, spec: {providerID: "%s"}}`,
			name, labels, kube.ProviderID(vm)))
		room := `{"cpu":"` + cpu + `","memory":"4Gi","pods":"110","ephemeral-storage":"30Gi"}`
		now := time.Now().UTC().Format(time.RFC3339)
		root("patch", "node", name, "--subresource=status", "-p", `{"status":{"capacity":`+room+`,"allocatable":`+room+
			`,"conditions":[{"type":"Ready","status":"True","lastHeartbeatTime":"`+now+`","lastTransitionTime":"`+now+`"}]}}`)
		// as the kubelet does; the autoscaler wants it
		create(`{apiVersion: storage.k8s.io/v1, kind: CSINode, metadata: {name: ` + name + `}, spec: {drivers: []}}`)
		// the API adds it to a new node, and the node controller would take it away
		root("taint", "node", name, "node.kubernetes.io/not-ready-")
	}
	root("create", "serviceaccount", "default")

	master, vm := uuid.New(), uuid.New()
	g := m.addGroup(cluster, store.NodeGroup{Name: "db", MaxSize: 3, CPU: 2, MemoryGB: 4, DiskSizeGB: 40, Labels: map[string]string{"pool": "db"}})
	small := m.addGroup(cluster, store.NodeGroup{Name: "small", MaxSize: 3, CPU: 1, MemoryGB: 4, DiskSizeGB: 40})
	addNode("master", master, "", "1")

	log := &buffer{}
	logger := logrus.New()
	logger.SetOutput(log)
	logger.SetLevel(logrus.DebugLevel)
	r := New(m, m, Settings{Program: path, ScaleDownAfter: 2 * time.Second}, logger)
	r.extra = []string{"--scan-interval=1s", "--scale-down-delay-after-add=1s", "--scale-down-delay-after-delete=1s", "--node-deletion-delay-timeout=5s"}
	stop := startRunner(t, r)
	t.Cleanup(func() {
		if t.Failed() {
			text := log.String()
			t.Log(text[max(0, len(text)-12000):])
		}
	})
	size := func(id uuid.UUID) int32 {
		row, err := m.NodeGroup(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return row.DesiredSize
	}

	create(`{apiVersion: v1, kind: Pod, metadata: {name: waits}, spec: {nodeSelector: {pool: db}, containers: [{name: c, image: x, resources: {requests: {cpu: 1500m, memory: 1Gi}}}]}}`)
	root("patch", "pod", "waits", "--subresource=status", "-p",
		`{"status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"no room"}]}}`)
	until(t, "a node for the pod", 40*time.Second, func() bool { return size(g) == 1 })
	if n := size(small); n != 0 {
		t.Errorf("%d nodes where the pod does not fit", n)
	}

	// the controller and the VM do their work; the pod is done, and another one of a ReplicaSet is there
	m.mu.Lock()
	m.vms[g] = append(m.vms[g], instance(vm, "InService"))
	m.mu.Unlock()
	addNode("worker", vm, ", pool: db", "2")
	root("delete", "pod", "waits", "--grace-period=0", "--force")
	create(`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web}, spec: {replicas: 1, selector: {matchLabels: {app: web}}, template: {metadata: {labels: {app: web}}, spec: {containers: [{name: c, image: x}]}}}}`)
	id := root("get", "replicaset", "web", "-o", "jsonpath={.metadata.uid}")
	create(`{apiVersion: v1, kind: Pod, metadata: {name: web, labels: {app: web}, ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: web, uid: ` + id +
		`, controller: true}]}, spec: {nodeName: worker, terminationGracePeriodSeconds: 0, containers: [{name: c, image: x, resources: {requests: {cpu: 100m}}}]}}`)
	until(t, "the node goes", 40*time.Second, func() bool {
		row, err := m.NodeGroup(t.Context(), g)
		return err == nil && slices.Equal(row.Leaving, []uuid.UUID{vm}) && row.DesiredSize == 0
	})
	if output, err := c.Root(t, "get", "pod", "web"); err == nil {
		t.Errorf("the pod was not evicted:\n%s", output)
	}
	if status := root("get", "configmap", "cluster-autoscaler-status", "-n", "kube-system", "-o", "jsonpath={.data.status}"); !strings.Contains(status, g.String()) {
		t.Error(status)
	}
	stop()
	for line := range strings.Lines(log.String()) {
		if strings.Contains(line, "orbidden") || strings.Contains(line, "nimplemented") || strings.Contains(line, "cannot list") {
			t.Error(line)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "ovks-autoscaler-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
