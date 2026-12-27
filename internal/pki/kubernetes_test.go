package pki

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Of a real Kubernetes: kubeadm, etcd, kube-apiserver and kubectl are in the directory
// OVKS_TEST_KUBERNETES, see `make test-kubernetes`.
func TestKubernetes(t *testing.T) {
	programs := os.Getenv("OVKS_TEST_KUBERNETES")
	if programs == "" {
		t.Skip("OVKS_TEST_KUBERNETES is not set")
	}
	b, dir := bundle(t), t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	write := func(name, content, mode string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(at(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		permissions := os.FileMode(0o600)
		if mode == "0644" {
			permissions = 0o644
		}
		if err := os.WriteFile(at(name), []byte(content), permissions); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) (string, error) {
		output, err := exec.CommandContext(t.Context(), filepath.Join(programs, name), args...).CombinedOutput()
		return string(output), err
	}

	for _, f := range b.ControlPlaneFiles() {
		write(strings.TrimPrefix(f.Path, "/etc/kubernetes/"), f.Content.Reveal(), f.Mode)
	}
	write("kubeadm.yaml", `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint: {advertiseAddress: 192.0.2.1}
nodeRegistration: {name: master, criSocket: "unix:///run/containerd/containerd.sock"}
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v1.37.4
certificatesDir: `+at("pki")+`
networking: {serviceSubnet: 10.96.0.0/12}
apiServer: {certSANs: [127.0.0.1]}
`, "0600")

	// kubeadm takes the authorities and makes the other certificates from them
	output, err := run("kubeadm", "init", "phase", "certs", "all", "--config", at("kubeadm.yaml"))
	if err != nil {
		t.Fatalf("kubeadm: %v\n%s", err, output)
	}
	for _, line := range []string{
		"Using existing ca certificate authority", "Using existing front-proxy-ca certificate authority",
		"Using existing etcd/ca certificate authority", `Using the existing "sa" key`,
	} {
		if !strings.Contains(output, line) {
			t.Errorf("kubeadm does not say %q", line)
		}
	}
	for _, f := range b.ControlPlaneFiles() {
		after, err := os.ReadFile(at(strings.TrimPrefix(f.Path, "/etc/kubernetes/")))
		if err != nil || string(after) != f.Content.Reveal() {
			t.Errorf("kubeadm has changed %s, %v", f.Path, err)
		}
	}
	if t.Failed() {
		t.Fatal(output)
	}

	start := func(name string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		var log bytes.Buffer
		command := exec.CommandContext(ctx, filepath.Join(programs, name), args...)
		command.Stdout, command.Stderr = &log, &log
		if err := command.Start(); err != nil {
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
	start("etcd", "--data-dir", at("etcd"), "--listen-client-urls", "https://127.0.0.1:12379",
		"--advertise-client-urls", "https://127.0.0.1:12379", "--listen-peer-urls", "http://127.0.0.1:12380",
		"--initial-cluster", "default=http://127.0.0.1:12380", "--initial-advertise-peer-urls", "http://127.0.0.1:12380",
		"--cert-file", at("pki/etcd/server.crt"), "--key-file", at("pki/etcd/server.key"),
		"--trusted-ca-file", at("pki/etcd/ca.crt"), "--client-cert-auth")
	start("kube-apiserver", "--etcd-servers", "https://127.0.0.1:12379", "--etcd-cafile", at("pki/etcd/ca.crt"),
		"--etcd-certfile", at("pki/apiserver-etcd-client.crt"), "--etcd-keyfile", at("pki/apiserver-etcd-client.key"),
		"--secure-port", "16443", "--bind-address", "127.0.0.1",
		"--tls-cert-file", at("pki/apiserver.crt"), "--tls-private-key-file", at("pki/apiserver.key"),
		"--client-ca-file", at("pki/ca.crt"), "--requestheader-client-ca-file", at("pki/front-proxy-ca.crt"),
		"--service-account-key-file", at("pki/sa.pub"), "--service-account-signing-key-file", at("pki/sa.key"),
		"--service-account-issuer", "https://kubernetes.default.svc", "--authorization-mode", "RBAC",
		"--service-cluster-ip-range", "10.96.0.0/12")

	const server = "https://127.0.0.1:16443"
	client, err := b.ClientCertificate("test", []string{"system:masters"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	write("root.crt", client.Certificate, "0600")
	write("root.key", client.Key.Reveal(), "0600")
	root := func(args ...string) (string, error) {
		return run("kubectl", append([]string{"--kubeconfig=/dev/null", "--server", server, "--certificate-authority",
			at("pki/ca.crt"), "--client-certificate", at("root.crt"), "--client-key", at("root.key")}, args...)...)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		if output, err = root("get", "--raw", "/readyz"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API is not up: %s", output)
		}
		time.Sleep(300 * time.Millisecond)
	}

	issue := func(ttl time.Duration) func(args ...string) (string, error) {
		t.Helper()
		file, _, err := b.AdminKubeconfig("prod", server, "admin@internal", ttl)
		if err != nil {
			t.Fatal(err)
		}
		write("kubeconfig-"+ttl.String(), file.Reveal(), "0600")
		return func(args ...string) (string, error) {
			return run("kubectl", append([]string{"--kubeconfig", at("kubeconfig-" + ttl.String())}, args...)...)
		}
	}
	admin := issue(time.Hour)
	if output, err = admin("auth", "whoami"); err != nil || !strings.Contains(output, "ovks:admin@internal") ||
		!strings.Contains(output, "ovks:admins") {
		t.Errorf("whoami: %v\n%s", err, output)
	}
	// the rights come from the binding only, and go with it
	if output, err = admin("get", "secrets", "-A"); err == nil || !strings.Contains(output, "Forbidden") {
		t.Errorf("without the binding: %v\n%s", err, output)
	}
	if output, err = root("create", "clusterrolebinding", "ovks:admins", "--clusterrole=cluster-admin", "--group="+AdminGroup); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	allowed := false
	for range 50 {
		if output, err = admin("get", "secrets", "-A"); err == nil {
			allowed = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !allowed {
		t.Errorf("with the binding: %s", output)
	}
	// the pair of the service accounts signs and checks a token
	if output, err = root("create", "namespace", "test"); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	if output, err = root("-n", "test", "create", "serviceaccount", "test"); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	token, err := root("-n", "test", "create", "token", "test")
	if err != nil {
		t.Fatalf("%v\n%s", err, token)
	}
	if output, err = run("kubectl", "--kubeconfig=/dev/null", "--server", server, "--certificate-authority", at("pki/ca.crt"),
		"--token", strings.TrimSpace(token), "auth", "whoami"); err != nil || !strings.Contains(output, "system:serviceaccount:test:test") {
		t.Errorf("the token of a service account: %v\n%s", err, output)
	}

	expired := issue(time.Second)
	time.Sleep(2 * time.Second)
	if output, err = expired("get", "secrets", "-A"); err == nil || !strings.Contains(output, "logged in") && !strings.Contains(output, "Unauthorized") {
		t.Errorf("an expired kubeconfig: %v\n%s", err, output)
	}
}
