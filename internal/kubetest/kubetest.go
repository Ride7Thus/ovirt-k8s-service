// Package kubetest runs a real Kubernetes API for tests: kubeadm makes its certificates from the
// authorities of a cluster, as on the first control plane node.
package kubetest

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// programsEnv is the directory with kubeadm, etcd, kube-apiserver and kubectl; `make
// test-kubernetes` sets it.
const programsEnv = "OVKS_TEST_KUBERNETES"

// Cluster is a running API.
type Cluster struct {
	Bundle *pki.Bundle
	// Server is the URL of the API
	Server string
	// CertsOutput is what kubeadm printed when it made the certificates
	CertsOutput string
	// Etcd is the address of its etcd
	Etcd string

	programs, dir string
}

type nothingStored struct{}

func (nothingStored) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	return secret.Text{}, store.ErrNotFound
}

func (nothingStored) AddClusterSecret(_ context.Context, _ uuid.UUID, _ string, value secret.Text) (secret.Text, error) {
	return value, nil
}

// Start starts the API and waits until it is ready. The test is skipped without the programs.
func Start(t *testing.T) *Cluster {
	t.Helper()
	return StartFor(t, nothingStored{}, uuid.New())
}

// StartFor is Start for a cluster that has its authorities in secrets.
func StartFor(t *testing.T, secrets pki.Secrets, cluster uuid.UUID) *Cluster {
	t.Helper()
	programs := os.Getenv(programsEnv)
	if programs == "" {
		t.Skip(programsEnv + " is not set: run make test-kubernetes")
	}
	c := &Cluster{programs: programs, dir: t.TempDir()}
	var err error
	if c.Bundle, err = pki.Ensure(t.Context(), secrets, cluster); err != nil {
		t.Fatal(err)
	}
	for _, f := range c.Bundle.ControlPlaneFiles() {
		c.Write(t, strings.TrimPrefix(f.Path, "/etc/kubernetes/"), f.Content.Reveal())
	}
	config := c.Write(t, "kubeadm.yaml", `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint: {advertiseAddress: 192.0.2.1}
nodeRegistration: {name: master, criSocket: "unix:///run/containerd/containerd.sock"}
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v1.37.4
certificatesDir: `+c.Path("pki")+`
networking: {serviceSubnet: 10.96.0.0/12}
apiServer: {certSANs: [127.0.0.1]}
`)
	if c.CertsOutput, err = c.Run(t, "kubeadm", "init", "phase", "certs", "all", "--config", config); err != nil {
		t.Fatalf("kubeadm: %v\n%s", err, c.CertsOutput)
	}

	etcd, peers, api := freePort(t), freePort(t), freePort(t)
	c.Server, c.Etcd = "https://127.0.0.1:"+api, "127.0.0.1:"+etcd
	c.start(t, "etcd", "--data-dir", c.Path("etcd"), "--listen-client-urls", "https://127.0.0.1:"+etcd,
		"--advertise-client-urls", "https://127.0.0.1:"+etcd, "--listen-peer-urls", "http://127.0.0.1:"+peers,
		"--initial-cluster", "default=http://127.0.0.1:"+peers, "--initial-advertise-peer-urls", "http://127.0.0.1:"+peers,
		"--cert-file", c.Path("pki/etcd/server.crt"), "--key-file", c.Path("pki/etcd/server.key"),
		"--trusted-ca-file", c.Path("pki/etcd/ca.crt"), "--client-cert-auth")
	c.start(t, "kube-apiserver", "--etcd-servers", "https://127.0.0.1:"+etcd, "--etcd-cafile", c.Path("pki/etcd/ca.crt"),
		"--etcd-certfile", c.Path("pki/apiserver-etcd-client.crt"), "--etcd-keyfile", c.Path("pki/apiserver-etcd-client.key"),
		"--secure-port", api, "--bind-address", "127.0.0.1",
		"--tls-cert-file", c.Path("pki/apiserver.crt"), "--tls-private-key-file", c.Path("pki/apiserver.key"),
		"--client-ca-file", c.Path("pki/ca.crt"), "--requestheader-client-ca-file", c.Path("pki/front-proxy-ca.crt"),
		"--service-account-key-file", c.Path("pki/sa.pub"), "--service-account-signing-key-file", c.Path("pki/sa.key"),
		"--service-account-issuer", "https://kubernetes.default.svc", "--authorization-mode", "RBAC", "--allow-privileged=true",
		"--service-cluster-ip-range", "10.96.0.0/12", "--enable-bootstrap-token-auth")

	client, err := c.Bundle.ClientCertificate("test", []string{"system:masters"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(t, "root.crt", client.Certificate)
	c.Write(t, "root.key", client.Key.Reveal())
	if output, err := Until(time.Minute, func() (string, error) { return c.Root(t, "get", "--raw", "/readyz") }); err != nil {
		t.Fatalf("the API is not up: %s", output)
	}
	return c
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

func (c *Cluster) start(t *testing.T, name string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var log bytes.Buffer
	command := exec.CommandContext(ctx, filepath.Join(c.programs, name), args...)
	command.Stdout, command.Stderr = &log, &log
	if err := command.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = command.Wait()
		if t.Failed() {
			t.Logf("%s:\n%s", name, log.String()[max(0, log.Len()-3000):])
		}
	})
}

// Path of a file of the cluster; pki/ is what /etc/kubernetes/pki is on a node.
func (c *Cluster) Path(name string) string { return filepath.Join(c.dir, name) }

// Write writes a file and returns its path.
func (c *Cluster) Write(t *testing.T, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(c.Path(name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return c.Path(name)
}

// Run runs one of the programs.
func (c *Cluster) Run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), filepath.Join(c.programs, name), args...).CombinedOutput()
	return string(output), err
}

// Kubectl asks the API with the given credentials only.
func (c *Cluster) Kubectl(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return c.Run(t, "kubectl", append([]string{
		"--kubeconfig=/dev/null", "--server", c.Server, "--certificate-authority", c.Path("pki/ca.crt"),
	}, args...)...)
}

// Root asks the API with all rights.
func (c *Cluster) Root(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return c.Kubectl(t, append([]string{"--client-certificate", c.Path("root.crt"), "--client-key", c.Path("root.key")}, args...)...)
}

// Until repeats something until it works or the time is over, and returns the last answer.
func Until(limit time.Duration, try func() (string, error)) (string, error) {
	deadline := time.Now().Add(limit)
	for {
		output, err := try()
		if err == nil || time.Now().After(deadline) {
			return output, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
