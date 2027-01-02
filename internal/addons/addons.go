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

// System makes every node run the kube-proxy and the CoreDNS of its own image, and keeps CoreDNS off the
// control plane when it can. It changes what kubeadm
// has made: without that the API refuses it.
//
//go:embed system.yaml
var System []byte

// Autoscaler gives the cluster-autoscaler of this service its rights, the ones of its release. It is
// applied where a node group has autoscaling.
//
//go:embed autoscaler.yaml
var Autoscaler []byte

// GatewayAPI are the kinds an application load balancer is asked for with. See `make addons`.
//
//go:embed gateway-api.yaml
var GatewayAPI []byte

// GatewayClass is the class of the Gateways that get an application load balancer of oVirt.
//
//go:embed gateway-class.yaml
var GatewayClass []byte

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
