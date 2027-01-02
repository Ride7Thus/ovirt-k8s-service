// Package kube talks to the Kubernetes API of a cluster.
package kube

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// timeout is for one request
	timeout = 10 * time.Second
	// certificateTTL is short: the certificate is made for each connection and cannot be revoked
	certificateTTL = 10 * time.Minute
	// TokenTTL is how long a node has for joining its cluster.
	TokenTTL = 15 * time.Minute
)

// Cluster is the API of a cluster.
type Cluster struct {
	api     kubernetes.Interface
	objects dynamic.Interface

	config      *rest.Config
	authorities *pki.Bundle
}

// Dial connects to the API of a cluster, whatever the address is.
type Dial = func(ctx context.Context, network, address string) (net.Conn, error)

// Through is how the APIs of the clusters are reached; nil: by their addresses.
type Through func(cluster uuid.UUID) Dial

// Connect is Through.Connect by the address.
func Connect(endpoint string, authorities *pki.Bundle) (*Cluster, error) {
	return Through(nil).Connect(endpoint, authorities)
}

// Connect makes a client with a certificate of its own. Nothing is sent yet. The group has all
// rights without a binding, which the service needs before there is any.
func (t Through) Connect(endpoint string, authorities *pki.Bundle) (*Cluster, error) {
	client, err := authorities.ClientCertificate("ovirt-k8s-service", []string{"system:masters"}, certificateTTL)
	if err != nil {
		return nil, err
	}
	config := &rest.Config{
		Host: endpoint, Timeout: timeout, UserAgent: "ovirt-k8s-service",
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   []byte(authorities.CACertificate()),
			CertData: []byte(client.Certificate), KeyData: []byte(client.Key.Reveal()),
		},
	}
	if t != nil {
		config.Dial = t(authorities.Cluster())
	}
	api, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("the client of the Kubernetes API: %w", err)
	}
	objects, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("the client of the Kubernetes API: %w", err)
	}
	return &Cluster{api: api, objects: objects, config: config, authorities: authorities}, nil
}

// BootstrapToken lets one node join a cluster.
type BootstrapToken struct {
	id     string
	secret secret.Text
}

// lowercase has the characters a token may have
var lowercase = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewBootstrapToken makes the token of a VM from its bootstrap key. So a node that asks again gets
// the same one, and the service does not have to keep it.
func NewBootstrapToken(vm uuid.UUID, key secret.Text) BootstrapToken {
	mac := hmac.New(sha256.New, []byte(key.Reveal()))
	mac.Write([]byte("bootstrap token of " + vm.String()))
	return BootstrapToken{id: tokenID(vm), secret: secret.New(lowercase.EncodeToString(mac.Sum(nil))[:16])}
}

func tokenID(vm uuid.UUID) string {
	sum := sha256.Sum256(vm[:])
	return lowercase.EncodeToString(sum[:])[:6]
}

// Text is the token as kubeadm takes it.
func (t BootstrapToken) Text() secret.Text { return secret.New(t.id + "." + t.secret.Reveal()) }

func tokenName(id string) string { return "bootstrap-token-" + id }

// AllowToken makes a token valid for TokenTTL from now on.
func (c *Cluster) AllowToken(ctx context.Context, token BootstrapToken, node string) error {
	object := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tokenName(token.id), Namespace: metav1.NamespaceSystem},
		Type:       corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"description":                    "ovirt-k8s-service: " + node,
			"token-id":                       token.id,
			"token-secret":                   token.secret.Reveal(),
			"expiration":                     time.Now().Add(TokenTTL).UTC().Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
		},
	}
	secrets := c.api.CoreV1().Secrets(metav1.NamespaceSystem)
	_, err := secrets.Create(ctx, object, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = secrets.Update(ctx, object, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("the bootstrap token of %s: %w", node, err)
	}
	return nil
}

// RevokeToken deletes the token of a VM. It is no error when there is none.
func (c *Cluster) RevokeToken(ctx context.Context, vm uuid.UUID) error {
	err := c.api.CoreV1().Secrets(metav1.NamespaceSystem).Delete(ctx, tokenName(tokenID(vm)), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("the bootstrap token of the VM %s: %w", vm, err)
	}
	return nil
}

// Issue is Through.Issue by the address.
func Issue(ctx context.Context, endpoint string, authorities *pki.Bundle, token BootstrapToken, node string) error {
	return Through(nil).Issue(ctx, endpoint, authorities, token, node)
}

// Issue makes the token of a joining node valid in its cluster.
func (t Through) Issue(ctx context.Context, endpoint string, authorities *pki.Bundle, token BootstrapToken, node string) error {
	cluster, err := t.Connect(endpoint, authorities)
	if err != nil {
		return err
	}
	return cluster.AllowToken(ctx, token, strings.ToLower(node))
}
