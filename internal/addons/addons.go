// Package addons has the manifests every cluster gets.
package addons

import (
	_ "embed"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
)

// Network is Cilium, the CNI. The nodes are not ready without it. See `make addons`.
//
//go:embed cilium.yaml
var Network []byte

// Access gives the users with a kubeconfig of this service all rights. They end with this object.
var Access = []byte(`apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: "` + pki.AdminGroup + `"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: "` + pki.AdminGroup + `"
`)
