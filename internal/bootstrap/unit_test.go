package bootstrap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func TestLimits(t *testing.T) {
	now := time.Now()
	l := newLimits()
	l.now = func() time.Time { return now }
	vm, token := uuid.New(), secret.New("token")
	for range nodeBurst {
		if after := l.wait(vm, token); after != 0 {
			t.Fatalf("wait %s", after)
		}
	}
	if after := l.wait(vm, token); after <= 0 || after > time.Second {
		t.Errorf("after the burst: wait %s", after)
	}
	// somebody without the token does not stop the VM, nor the other way round
	if l.wait(vm, secret.New("another")) != 0 || l.wait(uuid.New(), token) != 0 {
		t.Error("others wait too")
	}
	now = now.Add(time.Second)
	if after := l.wait(vm, token); after != 0 {
		t.Errorf("a second later: wait %s", after)
	}

	refused := 0
	for range 2 * allBurst {
		if l.wait(uuid.New(), token) > 0 {
			refused++
		}
	}
	if refused < allBurst/2 {
		t.Errorf("all together: %d refused", refused)
	}
	now = now.Add(2 * forgetAfter)
	l.wait(vm, token)
	if len(l.nodes) != 1 {
		t.Errorf("%d nodes are remembered", len(l.nodes))
	}
}

func TestConfig(t *testing.T) {
	bundle, err := pki.Ensure(t.Context(), kept{}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	for action, want := range map[openapi.BootstrapAction][]string{
		openapi.BootstrapActionInit: {
			"kind: ClusterConfiguration", "kubernetesVersion: v1.37.4", "controlPlaneEndpoint: api.0a1b2c3d.ovks.internal:6443",
			"- 203.0.113.10\n", "- 10.0.0.2\n", "podSubnet: 10.244.0.0/16", "ttl: 1m0s", "name: provider-id",
			"controllerManager:\n", "scheduler:\n", "name: profiling",
			"apiVersion: kubelet.config.k8s.io/v1beta1", "kind: KubeletConfiguration", "maxParallelImagePulls: 3", "serializeImagePulls: false",
		},
		openapi.BootstrapActionJoinControlPlane: {"controlPlane: {}", "apiServerEndpoint: api.0a1b2c3d.ovks.internal:6443", bundle.CAHash()},
		openapi.BootstrapActionJoin:             {"value: example.com/empty=,pool=default", "key: dedicated", "effect: NoExecute", bundle.CAHash()},
	} {
		p := planOf(action)
		p.bundle = bundle
		config, err := p.config()
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range append(want, p.providerID, p.token.Text().Reveal()) {
			if !strings.Contains(config.KubeadmConfig, text) {
				t.Errorf("%s: no %q in\n%s", action, text, config.KubeadmConfig)
			}
		}
		if internal := "https://prod-api.ovks.internal:6443"; action == openapi.BootstrapActionInit {
			p.cluster.InternalEndpoint = &internal
			if config, err = p.config(); err != nil || !strings.Contains(config.KubeadmConfig, "- prod-api.ovks.internal\n") {
				t.Errorf("the certificate has not the name in the network: %v\n%s", err, config.KubeadmConfig)
			}
		}
		p.cluster.VIPAddress = nil
		if _, err := p.config(); err == nil {
			t.Errorf("%s without an address of the API", action)
		}
	}
}

type kept struct{}

func (kept) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	return secret.Text{}, store.ErrNotFound
}

func (kept) AddClusterSecret(_ context.Context, _ uuid.UUID, _ string, value secret.Text) (secret.Text, error) {
	return value, nil
}

// kubeadm would give kube-proxy and CoreDNS images that the older nodes do not have.
func TestAnotherControlPlaneKeepsTheAddons(t *testing.T) {
	t.Parallel()
	for empty, skips := range map[bool]bool{true: false, false: true} {
		p := planOf(openapi.BootstrapActionInit)
		p.disk = &openapi.DataDisk{ID: uuid.New(), Path: etcdDirectory, MayBeEmpty: empty}
		documents, err := p.initialize()
		if err != nil {
			t.Fatal(err)
		}
		if _, has := documents[0]["skipPhases"]; has != skips {
			t.Errorf("may be empty %t: %v", empty, documents[0])
		}
	}
	p := planOf(openapi.BootstrapActionRestore)
	p.snapshot = &openapi.DataSnapshot{ID: uuid.New()}
	documents, err := p.initialize()
	if err != nil {
		t.Fatal(err)
	}
	registration, _ := documents[0]["nodeRegistration"].(object)
	if documents[0]["skipPhases"] == nil || registration["ignorePreflightErrors"] == nil {
		t.Errorf("from a backup: %v", documents[0])
	}
}
