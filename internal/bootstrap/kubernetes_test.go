package bootstrap

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func planOf(action openapi.BootstrapAction) plan {
	endpoint, vip, version := "https://203.0.113.10:6443", "10.0.0.2", "1.37.4"
	vm := uuid.New()
	p := plan{
		action: action, name: "prod-0a1b2c3d", providerID: "ovirt://" + vm.String(),
		token: kube.NewBootstrapToken(vm, secret.New("key")),
		cluster: &store.Cluster{
			ID: uuid.New(), ShortID: "0a1b2c3d", Name: "prod", Endpoint: &endpoint, VIPAddress: &vip, PlatformVersion: &version,
			PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12",
		},
	}
	if action == openapi.BootstrapActionJoin {
		p.nodeGroup = &store.NodeGroup{
			Labels: map[string]string{"pool": "default", "example.com/empty": ""},
			Taints: []openapi.Taint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}, {Key: "alone", Effect: "NoExecute"}},
		}
	}
	return p
}

func TestKubernetes(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	for _, action := range []openapi.BootstrapAction{
		openapi.BootstrapActionInit, openapi.BootstrapActionJoinControlPlane, openapi.BootstrapActionJoin,
	} {
		p := planOf(action)
		p.bundle = c.Bundle
		if action == openapi.BootstrapActionInit {
			p.disk = &openapi.DataDisk{ID: uuid.New(), Path: etcdDirectory}
		}
		config, err := p.config()
		if err != nil {
			t.Fatal(err)
		}
		path := c.Write(t, string(action)+".yaml", config.KubeadmConfig)
		if output, err := c.Run(t, "kubeadm", "config", "validate", "--config", path); err != nil {
			t.Errorf("%s: %v\n%s\n%s", action, err, output, config.KubeadmConfig)
		}
	}

	ctx, vm := t.Context(), uuid.New()
	token := kube.NewBootstrapToken(vm, secret.New("key"))
	whoami := func() (string, error) { return c.Kubectl(t, "--token", token.Text().Reveal(), "auth", "whoami") }
	for range 2 { // a node that asks again
		if err := kube.Issue(ctx, c.Server, c.Bundle, token, "prod-1"); err != nil {
			t.Fatal(err)
		}
	}
	output, err := kubetest.Until(10*time.Second, whoami)
	if err != nil || !strings.Contains(output, "system:bootstrappers:kubeadm:default-node-token") {
		t.Errorf("the token: %v\n%s", err, output)
	}
	api, err := kube.Connect(c.Server, c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := api.RevokeToken(ctx, vm); err != nil {
			t.Fatal(err)
		}
	}
	if output, err = kubetest.Until(10*time.Second, func() (string, error) {
		if output, err := whoami(); err == nil {
			return output, errors.New("still valid")
		}
		return "", nil
	}); err != nil {
		t.Errorf("after it was revoked: %s", output)
	}
}
