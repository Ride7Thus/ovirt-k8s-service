package kube

import (
	"regexp"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func TestBootstrapToken(t *testing.T) {
	vm, key := uuid.New(), secret.New("key")
	token := NewBootstrapToken(vm, key).Text().Reveal()
	if !regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`).MatchString(token) {
		t.Errorf("kubeadm does not take %q", token)
	}
	if NewBootstrapToken(vm, key).Text().Reveal() != token {
		t.Error("asked again: another token")
	}
	if NewBootstrapToken(vm, secret.New("another")).Text().Reveal() == token || NewBootstrapToken(uuid.New(), key).Text().Reveal() == token {
		t.Error("two nodes have the same token")
	}
}
