package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	dnsMoved = "ovirt-k8s-service/moved-at"
	// dnsAgain is when CoreDNS is asked to move once more: the other nodes may have been full.
	dnsAgain = time.Hour
)

// DNSReady tells whether the names of the services can be resolved.
func (c *Cluster) DNSReady(ctx context.Context) (bool, error) {
	deployment, err := c.api.AppsV1().Deployments(metav1.NamespaceSystem).Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("CoreDNS: %w", err)
	}
	return deployment.Status.AvailableReplicas > 0, nil
}

// MoveDNS starts CoreDNS anew, one pod after the other, when it is on the control plane or on a single
// node and could be on several workers: it starts before there are any, and pods do not move by
// themselves. When that node fails, or its VM is replaced, nobody could resolve a name. It tells
// whether it has done so.
func (c *Cluster) MoveDNS(ctx context.Context, nodes []Node) (bool, error) {
	workers, controlPlane := 0, map[string]bool{}
	for _, n := range nodes {
		if n.ControlPlane {
			controlPlane[n.Name] = true
		} else if n.Ready && !n.cordoned {
			workers++
		}
	}
	if workers == 0 {
		return false, nil
	}
	pods, err := c.api.CoreV1().Pods(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: "k8s-app=kube-dns"})
	if err != nil {
		return false, fmt.Errorf("the pods of CoreDNS: %w", err)
	}
	here, all, on := 0, 0, map[string]bool{}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		all++
		on[pod.Spec.NodeName] = true
		if controlPlane[pod.Spec.NodeName] {
			here++
		}
	}
	if !misplaced(here, all, len(on), workers) {
		return false, nil
	}
	deployments := c.api.AppsV1().Deployments(metav1.NamespaceSystem)
	deployment, err := deployments.Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("CoreDNS: %w", err)
	}
	now := time.Now().UTC()
	if at, err := time.Parse(time.RFC3339, deployment.Spec.Template.Annotations[dnsMoved]); err == nil && now.Sub(at) < dnsAgain {
		return false, nil
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{
		"metadata": map[string]any{"annotations": map[string]string{dnsMoved: now.Format(time.RFC3339)}},
	}}})
	if err != nil {
		return false, err
	}
	if _, err := deployments.Patch(ctx, "coredns", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("CoreDNS: %w", err)
	}
	return true, nil
}

// misplaced tells whether pods, some of them here on the control plane, would be better off on workers.
func misplaced(here, all, nodes, workers int) bool {
	if workers == 1 {
		// they keep apart: one of them stays on the control plane
		return all > 0 && here == all
	}
	return workers > 1 && (here > 0 || all > 1 && nodes == 1)
}
