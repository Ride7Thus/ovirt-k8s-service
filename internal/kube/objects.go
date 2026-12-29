package kube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"

	"k8s.io/apimachinery/pkg/api/meta"
)

// ProviderID is how Kubernetes names the VM of a node.
func ProviderID(vm uuid.UUID) string { return ProviderScheme + vm.String() }

// ProviderScheme is what every ProviderID begins with.
const ProviderScheme = "ovirt://"

// Ready asks the API whether it can work: its etcd included.
func (c *Cluster) Ready(ctx context.Context) error {
	return c.api.Discovery().RESTClient().Get().AbsPath("/readyz").Do(ctx).Error()
}

// Apply creates or changes the objects of a manifest (YAML documents) to what is in it. Fields it
// does not name stay as they are.
func (c *Cluster) Apply(ctx context.Context, manifest []byte) error {
	groups, err := restmapper.GetAPIGroupResources(c.api.Discovery())
	if err != nil {
		return fmt.Errorf("the kinds the API knows: %w", err)
	}
	mapper := restmapper.NewDiscoveryRESTMapper(groups)
	documents := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for {
		object := &unstructured.Unstructured{}
		if err := documents.Decode(object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("a manifest: %w", err)
		}
		if len(object.Object) == 0 {
			continue
		}
		kind := object.GroupVersionKind()
		name := kind.Kind + " " + object.GetName()
		mapping, err := mapper.RESTMapping(kind.GroupKind(), kind.Version)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		var resource dynamic.ResourceInterface = c.objects.Resource(mapping.Resource)
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			resource = c.objects.Resource(mapping.Resource).Namespace(object.GetNamespace())
		}
		if _, err := resource.Apply(ctx, object.GetName(), object, metav1.ApplyOptions{FieldManager: "ovirt-k8s-service", Force: true}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
}

// Node is a node as Kubernetes sees it.
type Node struct {
	Name string
	// VM is uuid.Nil for a node this service has not made
	VM             uuid.UUID
	Ready          bool
	KubeletVersion string
	InternalIP     string
	// ControlPlane: it has a part of the control plane, as kubeadm marks it
	ControlPlane bool

	labels   map[string]string
	taints   []corev1.Taint
	cordoned bool
	version  string
}

// Nodes lists the nodes.
func (c *Cluster) Nodes(ctx context.Context) ([]Node, error) {
	list, err := c.api.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("the nodes: %w", err)
	}
	nodes := make([]Node, len(list.Items))
	for i, item := range list.Items {
		node := Node{
			Name: item.Name, KubeletVersion: item.Status.NodeInfo.KubeletVersion, labels: item.Labels, taints: item.Spec.Taints,
			cordoned: item.Spec.Unschedulable, version: item.ResourceVersion,
		}
		_, node.ControlPlane = item.Labels["node-role.kubernetes.io/control-plane"]
		if id, ours := strings.CutPrefix(item.Spec.ProviderID, "ovirt://"); ours {
			node.VM, _ = uuid.Parse(id)
		}
		for _, condition := range item.Status.Conditions {
			node.Ready = node.Ready || condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
		}
		for _, address := range item.Status.Addresses {
			if address.Type == corev1.NodeInternalIP && node.InternalIP == "" {
				node.InternalIP = address.Address
			}
		}
		nodes[i] = node
	}
	return nodes, nil
}

// DNSReady tells whether the names of the services can be resolved.
func (c *Cluster) DNSReady(ctx context.Context) (bool, error) {
	deployment, err := c.api.AppsV1().Deployments(metav1.NamespaceSystem).Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("CoreDNS: %w", err)
	}
	return deployment.Status.AvailableReplicas > 0, nil
}
