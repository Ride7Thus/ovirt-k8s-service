package pki_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
)

func TestKubernetes(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)

	// kubeadm takes the authorities and makes the other certificates from them
	for _, line := range []string{
		"Using existing ca certificate authority", "Using existing front-proxy-ca certificate authority",
		"Using existing etcd/ca certificate authority", `Using the existing "sa" key`,
	} {
		if !strings.Contains(c.CertsOutput, line) {
			t.Errorf("kubeadm does not say %q:\n%s", line, c.CertsOutput)
		}
	}
	for _, f := range c.Bundle.ControlPlaneFiles() {
		after, err := os.ReadFile(c.Path(strings.TrimPrefix(f.Path, "/etc/kubernetes/")))
		if err != nil || string(after) != f.Content.Reveal() {
			t.Errorf("kubeadm has changed %s, %v", f.Path, err)
		}
	}

	issue := func(ttl time.Duration) func(args ...string) (string, error) {
		t.Helper()
		file, _, err := c.Bundle.AdminKubeconfig("prod", c.Server, "admin@internal", ttl)
		if err != nil {
			t.Fatal(err)
		}
		path := c.Write(t, "kubeconfig-"+ttl.String(), file.Reveal())
		return func(args ...string) (string, error) {
			return c.Run(t, "kubectl", append([]string{"--kubeconfig", path}, args...)...)
		}
	}
	admin := issue(time.Hour)
	output, err := admin("auth", "whoami")
	if err != nil || !strings.Contains(output, "ovks:admin@internal") || !strings.Contains(output, "ovks:admins") {
		t.Errorf("whoami: %v\n%s", err, output)
	}
	// the rights come from the binding only, and go with it
	if output, err = admin("get", "secrets", "-A"); err == nil || !strings.Contains(output, "Forbidden") {
		t.Errorf("without the binding: %v\n%s", err, output)
	}
	if output, err = c.Root(t, "create", "clusterrolebinding", "ovks:admins", "--clusterrole=cluster-admin", "--group="+pki.AdminGroup); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	if output, err = kubetest.Until(10*time.Second, func() (string, error) { return admin("get", "secrets", "-A") }); err != nil {
		t.Errorf("with the binding: %s", output)
	}
	// the pair of the service accounts signs and checks a token
	if output, err = c.Root(t, "create", "namespace", "test"); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	if output, err = c.Root(t, "-n", "test", "create", "serviceaccount", "test"); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	token, err := c.Root(t, "-n", "test", "create", "token", "test")
	if err != nil {
		t.Fatalf("%v\n%s", err, token)
	}
	if output, err = c.Kubectl(t, "--token", strings.TrimSpace(token), "auth", "whoami"); err != nil ||
		!strings.Contains(output, "system:serviceaccount:test:test") {
		t.Errorf("the token of a service account: %v\n%s", err, output)
	}

	expired := issue(time.Second)
	time.Sleep(2 * time.Second)
	if output, err = expired("get", "secrets", "-A"); err == nil || !strings.Contains(output, "logged in") && !strings.Contains(output, "Unauthorized") {
		t.Errorf("an expired kubeconfig: %v\n%s", err, output)
	}
}
