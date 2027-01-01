package kube

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// kubeadm keeps the configuration of the cluster here; the next control plane nodes are made from it
	kubeadmConfig  = "kubeadm-config"
	kubeadmCluster = "ClusterConfiguration"
)

var kubernetesVersion = regexp.MustCompile(`(?m)^kubernetesVersion: .*$`)

// SetVersion gives the next control plane nodes their version of Kubernetes. They must have its images:
// kubeadm takes the version from here, not its own.
func (c *Cluster) SetVersion(ctx context.Context, version string) error {
	maps := c.api.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	config, err := maps.Get(ctx, kubeadmConfig, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the configuration of kubeadm: %w", err)
	}
	before := config.Data[kubeadmCluster]
	if !kubernetesVersion.MatchString(before) {
		return errors.New("the configuration of kubeadm has no version")
	}
	after := kubernetesVersion.ReplaceAllLiteralString(before, "kubernetesVersion: v"+strings.TrimPrefix(version, "v"))
	if after == before {
		return nil
	}
	config.Data[kubeadmCluster] = after
	if _, err := maps.Update(ctx, config, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("the configuration of kubeadm: %w", err)
	}
	return nil
}
