package bootstrap

import (
	"fmt"
	"slices"
	"strings"
)

// Versions are the minor versions of Kubernetes this service was tested with: the configuration of
// kubeadm, the CNI and the cluster-autoscaler it brings fit them. Before another one is added,
// `make test-node-image` and `make test-node-upgrade` have to pass with it.
var Versions = []string{"1.36", "1.37"}

// CheckVersion refuses the other ones. Users read the error.
func CheckVersion(minor string) error {
	if slices.Contains(Versions, minor) {
		return nil
	}
	return fmt.Errorf("this version of the service does not support Kubernetes %s, only %s", minor, strings.Join(Versions, ", "))
}
