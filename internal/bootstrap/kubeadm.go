package bootstrap

import (
	"bytes"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	apiPort   = "6443"
	localhost = "127.0.0.1"
	// initTokenTTL: kubeadm init needs a token, or it makes one for a day. Nobody uses it.
	initTokenTTL = "1m0s"
)

type object = map[string]any

// plan is all that goes into the configuration of a node.
type plan struct {
	action    openapi.BootstrapAction
	cluster   *store.Cluster
	nodeGroup *store.NodeGroup
	// name of the node, and the providerID of its kubelet
	name       string
	providerID string
	bundle     *pki.Bundle
	token      kube.BootstrapToken
	// disk has the data of etcd; nil: it is on the disk of the VM
	disk *openapi.DataDisk
	// snapshot is what that data is made from, when there is no such disk
	snapshot *openapi.DataSnapshot
}

// apiName is the name of the API inside of the cluster. On a control plane node it leads to the
// node itself: a node is in the pool of the load balancer only after it has joined.
func apiName(cluster *store.Cluster) string { return "api." + cluster.ShortID + ".ovks.internal" }

func (p plan) config() (*openapi.BootstrapConfig, error) {
	c := p.cluster
	if c.VIPAddress == nil || c.Endpoint == nil || c.PlatformVersion == nil {
		return nil, fmt.Errorf("the cluster %s has nodes, but no address or version yet", c.ID)
	}
	leadsTo := func(ip string) []openapi.HostsEntry {
		return []openapi.HostsEntry{{IP: ip, Names: []string{apiName(c)}}}
	}
	config := &openapi.BootstrapConfig{
		Action: p.action, ClusterID: c.ID, NodeName: p.name, ProviderID: p.providerID,
		Files: []openapi.BootstrapFile{}, HostsAfter: []openapi.HostsEntry{}, DataDisk: p.disk, Snapshot: p.snapshot,
	}
	var documents []object
	switch p.action {
	case openapi.BootstrapActionInit, openapi.BootstrapActionRestore:
		initialize, err := p.initialize()
		if err != nil {
			return nil, err
		}
		documents, config.Hosts = initialize, leadsTo(localhost)
	case openapi.BootstrapActionJoinControlPlane:
		documents, config.Hosts, config.HostsAfter = []object{p.join()}, leadsTo(*c.VIPAddress), leadsTo(localhost)
	case openapi.BootstrapActionJoin:
		documents, config.Hosts = []object{p.join()}, leadsTo(*c.VIPAddress)
	default:
		return nil, fmt.Errorf("no configuration for %q", p.action)
	}
	if p.action != openapi.BootstrapActionJoin {
		for _, f := range p.bundle.ControlPlaneFiles() {
			config.Files = append(config.Files, openapi.BootstrapFile{Path: f.Path, Mode: f.Mode, Content: f.Content.Reveal()})
		}
	}
	var text bytes.Buffer
	encoder := yaml.NewEncoder(&text)
	for _, document := range documents {
		if document["apiVersion"] == nil {
			document["apiVersion"] = "kubeadm.k8s.io/v1beta4"
		}
		if err := encoder.Encode(document); err != nil {
			return nil, err
		}
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	config.KubeadmConfig = text.String()
	return config, nil
}

func (p plan) initialize() ([]object, error) {
	c := p.cluster
	public, err := url.Parse(*c.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("the endpoint of the cluster %s: %w", c.ID, err)
	}
	names := []string{public.Hostname(), *c.VIPAddress, apiName(c), localhost}
	if c.InternalEndpoint != nil {
		internal, err := url.Parse(*c.InternalEndpoint)
		if err != nil {
			return nil, fmt.Errorf("the internal endpoint of the cluster %s: %w", c.ID, err)
		}
		names = append(names, internal.Hostname())
	}
	registration := p.registration()
	if p.disk != nil || p.snapshot != nil {
		// the data of the VM before, or lost+found
		registration["ignorePreflightErrors"] = []string{"DirAvailable-" + strings.ReplaceAll(etcdDirectory, "/", "-")}
	}
	initialize := object{
		"kind":             "InitConfiguration",
		"nodeRegistration": registration,
		"bootstrapTokens":  []object{{"token": p.token.Text().Reveal(), "ttl": initTokenTTL}},
	}
	if p.disk != nil && !p.disk.MayBeEmpty || p.snapshot != nil {
		// kube-proxy and CoreDNS are there. kubeadm would give them the images of this node, which the
		// others do not have: see addons.System
		initialize["skipPhases"] = []string{"addon"}
	}
	// nobody looks at the profiles of the control plane, and they tell about its inside
	hardened := []object{{"name": "profiling", "value": "false"}}
	return []object{initialize, {
		"kind":                 "ClusterConfiguration",
		"kubernetesVersion":    "v" + strings.TrimPrefix(*c.PlatformVersion, "v"),
		"clusterName":          c.Name,
		"controlPlaneEndpoint": net.JoinHostPort(apiName(c), apiPort),
		"networking":           object{"podSubnet": c.PodCIDR, "serviceSubnet": c.ServiceCIDR},
		// the certificate of every control plane node is made from it
		"apiServer":         object{"certSANs": names, "extraArgs": hardened},
		"controllerManager": object{"extraArgs": hardened},
		"scheduler":         object{"extraArgs": hardened},
	}, {
		// for all nodes, kubeadm keeps it in the cluster. By default the kubelet pulls one image after the
		// other, and one that hangs keeps all others from the node
		"apiVersion": "kubelet.config.k8s.io/v1beta1", "kind": "KubeletConfiguration",
		"serializeImagePulls": false, "maxParallelImagePulls": 3,
	}}, nil
}

func (p plan) join() object {
	document := object{
		"kind":             "JoinConfiguration",
		"nodeRegistration": p.registration(),
		"discovery": object{"bootstrapToken": object{
			"token":             p.token.Text().Reveal(),
			"apiServerEndpoint": net.JoinHostPort(apiName(p.cluster), apiPort),
			"caCertHashes":      []string{p.bundle.CAHash()},
		}},
	}
	if p.action == openapi.BootstrapActionJoinControlPlane {
		document["controlPlane"] = object{}
	}
	return document
}

func (p plan) registration() object {
	arguments := []object{{"name": "provider-id", "value": p.providerID}}
	registration := object{"name": p.name, "criSocket": "unix:///run/containerd/containerd.sock"}
	if g := p.nodeGroup; g != nil {
		// there from the start, so that no pod comes before them
		if len(g.Labels) > 0 {
			var labels []string
			for _, name := range slices.Sorted(maps.Keys(g.Labels)) {
				labels = append(labels, name+"="+g.Labels[name])
			}
			arguments = append(arguments, object{"name": "node-labels", "value": strings.Join(labels, ",")})
		}
		if len(g.Taints) > 0 {
			registration["taints"] = g.Taints
		}
	}
	registration["kubeletExtraArgs"] = arguments
	return registration
}
