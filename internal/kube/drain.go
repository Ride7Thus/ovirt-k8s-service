package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// lost is how long after its end a pod counts as gone on a node that does not answer: its kubelet
// will not confirm it.
const lost = time.Minute

// NodeSettings are the labels and taints of a node group.
type NodeSettings struct {
	Labels map[string]string
	Taints []openapi.Taint
	// RetiredLabels and RetiredTaints are taken away; of a taint the key and the effect count
	RetiredLabels []string
	RetiredTaints []openapi.Taint
}

// SetNode gives a node the labels and taints of its group. Others stay as they are, and nothing is
// sent when all is right.
func (c *Cluster) SetNode(ctx context.Context, node Node, want NodeSettings) error {
	labels := map[string]any{}
	for key, value := range want.Labels {
		if has, there := node.labels[key]; !there || has != value {
			labels[key] = value
		}
	}
	for _, key := range want.RetiredLabels {
		if _, there := node.labels[key]; there {
			labels[key] = nil
		}
	}
	taints := slices.DeleteFunc(slices.Clone(node.taints), func(t corev1.Taint) bool {
		return slices.ContainsFunc(append(slices.Clone(want.RetiredTaints), want.Taints...), func(o openapi.Taint) bool {
			return o.Key == t.Key && string(o.Effect) == string(t.Effect)
		})
	})
	for _, t := range want.Taints {
		taints = append(taints, corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
	}
	same := len(taints) == len(node.taints)
	for _, t := range taints {
		same = same && slices.ContainsFunc(node.taints, func(o corev1.Taint) bool {
			return o.Key == t.Key && o.Value == t.Value && o.Effect == t.Effect
		})
	}
	if same && len(labels) == 0 {
		return nil
	}
	change := map[string]any{}
	// the list of the taints is replaced as a whole: not if somebody has changed it meanwhile
	metadata := map[string]any{"resourceVersion": node.version}
	if len(labels) > 0 {
		metadata["labels"] = labels
	}
	change["metadata"] = metadata
	if !same {
		change["spec"] = map[string]any{"taints": taints}
	}
	return c.patchNode(ctx, node.Name, change)
}

func (c *Cluster) patchNode(ctx context.Context, name string, change map[string]any) error {
	patch, err := json.Marshal(change)
	if err != nil {
		return err
	}
	if _, err := c.api.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("the node %s: %w", name, err)
	}
	return nil
}

// Drain takes one step at emptying a node: no pod comes any more, and those there are asked to
// leave. It returns the ones that are still there. A PodDisruptionBudget may hold one back; call it
// again. The pods of a DaemonSet and the ones of the kubelet itself stay.
func (c *Cluster) Drain(ctx context.Context, node Node) ([]string, error) {
	if !node.cordoned {
		if err := c.patchNode(ctx, node.Name, map[string]any{"spec": map[string]any{"unschedulable": true}}); err != nil {
			return nil, err
		}
	}
	pods, err := c.api.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node.Name})
	if err != nil {
		return nil, fmt.Errorf("the pods of %s: %w", node.Name, err)
	}
	var left []string
	var failures []error
	for i := range pods.Items {
		pod := &pods.Items[i]
		if stays(pod) {
			continue
		}
		name := pod.Namespace + "/" + pod.Name
		if pod.DeletionTimestamp != nil {
			if node.Ready || time.Since(pod.DeletionTimestamp.Time) < lost {
				left = append(left, name)
			}
			continue
		}
		err := c.evict(ctx, pod)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil && !apierrors.IsTooManyRequests(err):
			failures = append(failures, fmt.Errorf("the pod %s: %w", name, err))
		}
		left = append(left, name)
	}
	return left, errors.Join(failures...)
}

func (c *Cluster) evict(ctx context.Context, pod *corev1.Pod) error {
	return c.api.PolicyV1().RESTClient().Post().
		AbsPath("/api/v1").Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
		// the client would wait for a budget as long as the API says, and the other pods with it
		MaxRetries(0).
		Body(&policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
			// not another one that has got its name
			DeleteOptions: &metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(pod.UID))},
		}).Do(ctx).Error()
}

func stays(pod *corev1.Pod) bool {
	if _, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return true
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == "DaemonSet"
}

// DeleteNode deletes the object of a node. It is no error when there is none.
func (c *Cluster) DeleteNode(ctx context.Context, name string) error {
	if err := c.api.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("the node %s: %w", name, err)
	}
	return nil
}
