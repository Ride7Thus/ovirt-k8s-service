package neighbours_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type world struct {
	*neighbours.Neighbours
	engine      *fake.Engine
	ovn         *fake.OVN
	autoscaling *fake.Autoscaling
	logs        *bytes.Buffer
}

func start(t *testing.T, change func(*config.Config)) *world {
	t.Helper()
	w := &world{engine: fake.NewEngine(t), ovn: fake.NewOVN(t), logs: &bytes.Buffer{}}
	w.autoscaling = fake.NewAutoscaling(t, w.engine, w.ovn)
	cfg := &config.Config{
		Engine:      config.Engine{URL: w.engine.URL, Username: fake.Username, Password: fake.Password},
		Autoscaling: config.Autoscaling{URL: w.autoscaling.URL, Profile: w.autoscaling.Profile},
		API:         config.API{PublicCAFile: fake.CAFile(t)},
		ProviderOVN: config.ProviderOVN{KeystoneURL: w.ovn.Keystone()},
	}
	if change != nil {
		change(cfg)
	}
	logger, err := logging.New(w.logs, "info")
	if err != nil {
		t.Fatal(err)
	}
	if w.Neighbours, err = neighbours.New(cfg, logger); err != nil {
		t.Fatal(err)
	}
	return w
}

// expect compares "<state> <version> <message>" by the service.
func expect(t *testing.T, got []openapi.Dependency, want map[openapi.DependencyName]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d services", len(got))
	}
	for _, d := range got {
		text := string(d.State)
		for _, part := range []*string{d.Version, d.Message} {
			if part != nil {
				text += " " + *part
			}
		}
		if !strings.HasPrefix(text, want[d.Name]) {
			t.Errorf("%s: %q instead of %q", d.Name, text, want[d.Name])
		}
	}
}

func TestAllThere(t *testing.T) {
	w := start(t, nil)
	for range 3 {
		expect(t, w.Dependencies(), map[openapi.DependencyName]string{
			"autoscaling": "Ok 2.3.0", "provider-ovn": "Ok", "engine": "Ok 4.5.6-1.el9",
		})
	}
	if calls := len(w.autoscaling.Calls()); calls != 1 {
		t.Errorf("asked %d times", calls)
	}
	if err := w.Ready(); err != nil {
		t.Error(err)
	}
}

// The clusters do without application load balancers.
func TestLoadBalancing(t *testing.T) {
	w := start(t, func(c *config.Config) { c.ALB.URL = "http://127.0.0.1:1" })
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling": "Ok", "provider-ovn": "Ok", "engine": "Ok", "loadbalancing": "Unavailable does not answer",
	})
	if err := w.Ready(); err != nil {
		t.Error(err)
	}
	address := fake.NewALB(t, w.ovn).URL
	w = start(t, func(c *config.Config) { c.ALB.URL = address })
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling": "Ok", "provider-ovn": "Ok", "engine": "Ok", "loadbalancing": "Ok",
	})
}

func TestTooOld(t *testing.T) {
	w := start(t, nil)
	w.autoscaling.SetVersion("2.0.0")
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling":  "TooOld 2.0.0 ovirt-autoscaling 2.0.0 is too old: 2.3.0 or later is needed",
		"provider-ovn": "Ok", "engine": "Ok",
	})
	if err := w.Ready(); err == nil || !strings.Contains(err.Error(), "2.0.0 is too old: 2.3.0 or later is needed") {
		t.Errorf("got %v", err)
	}
	// after the update nobody has to wait
	w.autoscaling.SetVersion("2.3.0")
	if err := w.Ready(); err != nil {
		t.Error(err)
	}
}

func TestNotConfigured(t *testing.T) {
	w := start(t, func(c *config.Config) { *c = config.Config{} })
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling": "Unavailable [AUTOSCALING] url is not set", "engine": "Unavailable [ENGINE] url is not set",
		"provider-ovn": "Unavailable [PROVIDER_OVN] keystone-url is not set",
	})
	if err := w.Ready(); err == nil {
		t.Error("ready without neighbours")
	}
	w = start(t, func(c *config.Config) { c.Engine.Password = secret.Text{} })
	account := "Unavailable [ENGINE] username and password are not set"
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling": account, "engine": account, "provider-ovn": account,
	})
}

func TestNotReadyWithoutSettings(t *testing.T) {
	for want, change := range map[string]func(*config.Config){
		"cluster-configuration-profile-id is not set": func(c *config.Config) { c.Autoscaling.Profile = uuid.Nil },
		"public-ca-file": func(c *config.Config) { c.API.PublicCAFile = "/no/such/file" },
		"no certificate": func(c *config.Config) { c.API.PublicCAFile = "neighbours_test.go" },
	} {
		if err := start(t, change).Ready(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// The messages are public: what helps an attacker is in the log only.
func TestFailures(t *testing.T) {
	w := start(t, func(c *config.Config) {
		c.Engine.Password = secret.New("wrong-password")
		c.Autoscaling.URL = "http://127.0.0.1:1"
	})
	refused := "Unavailable does not accept the account of the service"
	expect(t, w.Dependencies(), map[openapi.DependencyName]string{
		"autoscaling": refused, "engine": refused, "provider-ovn": refused,
	})
	if strings.Contains(w.logs.String(), "wrong-password") {
		t.Error("the password is in the log")
	}

	w = start(t, func(c *config.Config) { c.Autoscaling.URL = "http://127.0.0.1:1" })
	w.ovn.Fail("listProviders", fake.Status(http.StatusBadGateway), fake.Status(http.StatusBadGateway))
	want := map[openapi.DependencyName]string{
		"autoscaling": "Unavailable does not answer", "engine": "Ok", "provider-ovn": "Unavailable answers with the error 502",
	}
	expect(t, w.Dependencies(), want)
	if err := w.Ready(); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("got %v", err)
	}
	if lines := strings.Count(w.logs.String(), "127.0.0.1:1"); lines != 1 {
		t.Errorf("the address is in %d lines of the log:\n%s", lines, w.logs)
	}
}
