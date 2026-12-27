// Package validation has the rules for requests that the contract (api/openapi) cannot express:
// how the fields of a request go together, and the formats of SSH keys, labels and networks.
//
// The contract is checked first, so a value here has the right type and is within its limits.
// No message repeats the value: it may be a private key pasted by mistake.
package validation

import (
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// Errors are the fields of a request that are not valid.
type Errors []openapi.FieldError

// Error lists the fields in one line.
func (e Errors) Error() string {
	lines := make([]string, len(e))
	for i, f := range e {
		lines[i] = f.Message
		if f.Field != "" {
			lines[i] = f.Field + ": " + f.Message
		}
	}
	return strings.Join(lines, "; ")
}

func (e *Errors) add(field, format string, args ...any) {
	*e = append(*e, openapi.FieldError{Field: field, Message: fmt.Sprintf(format, args...)})
}

// ClusterCreate checks a new cluster; replicas are the sizes of a control plane the service can
// create.
func ClusterCreate(c *openapi.ClusterCreate, replicas []int32) Errors {
	var errs Errors
	if !slices.Contains(replicas, c.ControlPlane.Replicas) {
		errs.add("control_plane.replicas", "this version of the service supports %s", join(replicas))
	}
	errs.networks(c.Network)
	errs.sshKeys(c.SSHAuthorizedKeys)
	errs.tags(c.Tags)
	return errs
}

// ClusterUpdate checks a change of a cluster.
func ClusterUpdate(c *openapi.ClusterUpdate) Errors {
	var errs Errors
	errs.sshKeys(c.SSHAuthorizedKeys)
	errs.tags(c.Tags)
	return errs
}

// KubernetesVersionCreate checks a new version of the catalog.
func KubernetesVersionCreate(v *openapi.KubernetesVersionCreate) Errors {
	var errs Errors
	errs.patch(v.Version, v.Patch)
	return errs
}

// KubernetesVersionUpdate checks a change of a version of the catalog.
func KubernetesVersionUpdate(version string, v *openapi.KubernetesVersionUpdate) Errors {
	var errs Errors
	if v.Patch != nil {
		errs.patch(version, *v.Patch)
	}
	return errs
}

// NodeGroupCreate checks a new node group.
func NodeGroupCreate(g *openapi.NodeGroupCreate) Errors {
	errs := Scaling(g.Scaling)
	errs.labels(g.Labels)
	errs.taints(g.Taints)
	return errs
}

// NodeGroupUpdate checks a change of a node group. A size left out is not known here: check the
// result of the change with Scaling.
func NodeGroupUpdate(g *openapi.NodeGroupUpdate) Errors {
	var errs Errors
	if s := g.Scaling; s != nil {
		errs.scaling(s.MinSize, s.DesiredSize, s.MaxSize)
	}
	errs.labels(g.Labels)
	errs.taints(g.Taints)
	return errs
}

// Scaling checks the sizes of a node group.
func Scaling(s openapi.Scaling) Errors {
	var errs Errors
	errs.scaling(&s.MinSize, &s.DesiredSize, &s.MaxSize)
	return errs
}

func (e *Errors) scaling(minimum, desired, maximum *int32) {
	if minimum != nil && maximum != nil && *minimum > *maximum {
		e.add("scaling.max_size", "must not be less than min_size")
	}
	if desired == nil {
		return
	}
	if minimum != nil && *desired < *minimum {
		e.add("scaling.desired_size", "must not be less than min_size")
	}
	if maximum != nil && *desired > *maximum {
		e.add("scaling.desired_size", "must not be more than max_size")
	}
}

func (e *Errors) patch(version, patch string) {
	if !strings.HasPrefix(patch, version+".") {
		e.add("patch", "must be a release of %s", version)
	}
}

// networks: kubeadm gives every node a /24 of the pod network and takes at most 2^16 of them; the
// API server takes at most 20 bits of service addresses, kubeadm needs 10 addresses there.
func (e *Errors) networks(n openapi.ClusterNetworkCreate) {
	pods, podsValid := e.cidr("network.pod_cidr", n.PodCidr, 8, 24)
	services, servicesValid := e.cidr("network.service_cidr", n.ServiceCidr, 12, 28)
	if podsValid && servicesValid && pods.Overlaps(services) {
		e.add("network.service_cidr", "must not overlap pod_cidr")
	}
}

func (e *Errors) cidr(field, value string, shortest, longest int) (netip.Prefix, bool) {
	prefix, err := netip.ParsePrefix(value)
	switch {
	case err != nil || !prefix.Addr().Is4():
		e.add(field, "must be an IPv4 network, e.g. 10.244.0.0/16")
	case prefix != prefix.Masked():
		e.add(field, "must be the address of the network: %s", prefix.Masked())
	case prefix.Bits() < shortest || prefix.Bits() > longest:
		e.add(field, "must be a /%d to /%d network", shortest, longest)
	default:
		return prefix, true
	}
	return netip.Prefix{}, false
}

func (e *Errors) sshKeys(keys *openapi.SSHAuthorizedKeys) {
	if keys == nil {
		return
	}
	for i, key := range *keys {
		field := fmt.Sprintf("ssh_authorized_keys.%d", i)
		switch {
		case strings.Contains(key, "PRIVATE KEY"):
			e.add(field, "is a private key: use the public one (.pub)")
		// a line break would smuggle a second line into authorized_keys
		case strings.ContainsAny(key, "\r\n\x00"):
			e.add(field, "must be one line")
		default:
			if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key)); err != nil {
				e.add(field, "must be a public key, as in authorized_keys")
			}
		}
	}
}

func (e *Errors) tags(tags *openapi.Tags) {
	if tags == nil {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(*tags)) {
		switch {
		case key == "" || utf8.RuneCountInString(key) > 128:
			e.add("tags."+key, "the key must have 1 to 128 characters")
		case strings.HasPrefix(key, "ovks:"):
			e.add("tags."+key, "keys with ovks: are reserved for the service")
		}
	}
}

func (e *Errors) labels(labels *openapi.NodeLabels) {
	if labels == nil {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(*labels)) {
		if !e.labelKey("labels."+key, key) {
			continue
		}
		if reservedLabel(key) {
			e.add("labels."+key, "is reserved for Kubernetes")
		}
	}
}

func (e *Errors) taints(taints *openapi.Taints) {
	if taints == nil {
		return
	}
	type id struct {
		key    string
		effect openapi.TaintEffect
	}
	seen := map[id]bool{}
	for i, taint := range *taints {
		field := fmt.Sprintf("taints.%d.key", i)
		if !e.labelKey(field, taint.Key) {
			continue
		}
		if seen[id{taint.Key, taint.Effect}] {
			e.add(field, "there is another taint with this key and effect")
		}
		seen[id{taint.Key, taint.Effect}] = true
	}
}

var (
	labelName   = regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`)
	labelPrefix = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// labelKey: a "qualified name" of Kubernetes, [<DNS name>/]<name>.
func (e *Errors) labelKey(field, key string) bool {
	prefix, name, prefixed := strings.Cut(key, "/")
	if !prefixed {
		prefix, name = "", key
	}
	if len(name) > 63 || !labelName.MatchString(name) ||
		prefixed && (len(prefix) > 253 || !labelPrefix.MatchString(prefix)) {
		e.add(field, "the key must be a name of up to 63 letters, digits, '-', '_' and '.', "+
			"optionally after a DNS name and '/'")
		return false
	}
	return true
}

// reservedLabel tells whether the kubelet refuses to start with the label (--node-labels). It
// also takes some old names, which are of no use for new nodes.
func reservedLabel(key string) bool {
	if key == "topology.kubernetes.io/region" || key == "topology.kubernetes.io/zone" {
		return false
	}
	prefix, _, prefixed := strings.Cut(key, "/")
	if !prefixed || within(prefix, "node.kubernetes.io") || within(prefix, "kubelet.kubernetes.io") {
		return false
	}
	return within(prefix, "kubernetes.io") || within(prefix, "k8s.io")
}

func within(name, domain string) bool {
	return name == domain || strings.HasSuffix(name, "."+domain)
}

func join(numbers []int32) string {
	s := make([]string, len(numbers))
	for i, n := range numbers {
		s[i] = fmt.Sprint(n)
	}
	return strings.Join(s, ", ")
}
