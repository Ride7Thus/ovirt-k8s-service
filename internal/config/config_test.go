package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultsWithoutFiles(t *testing.T) {
	c, warnings, err := config.Load(t.TempDir(), t.TempDir(), nil)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("err %v, warnings %v", err, warnings)
	}
	if got := c.API.Address(); got != "127.0.0.1:8096" {
		t.Errorf("address %s", got)
	}
	if got := c.Clusters.Address(); got != ":9443" {
		t.Errorf("address for the clusters %s", got)
	}
}

func TestClusters(t *testing.T) {
	c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{
		"OVIRT_K8S_SERVICE__CLUSTERS__HOST=10.0.0.1", "OVIRT_K8S_SERVICE__CLUSTERS__PORT=9444",
	})
	if err != nil || c.Clusters.Address() != "10.0.0.1:9444" {
		t.Errorf("%v %+v", err, c)
	}
	for _, port := range []string{"0", "65536", "http"} {
		if _, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__CLUSTERS__PORT=" + port}); err == nil {
			t.Errorf("the port %s", port)
		}
	}
	for domain, want := range map[string]string{"": "", "K8s.Example.org.": "k8s.example.org"} {
		if c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__CLUSTERS__DNS_DOMAIN=" + domain}); err != nil || c.Clusters.DNSDomain != want {
			t.Errorf("the domain %q: %v %+v", domain, err, c)
		}
	}
	for _, domain := range []string{"internal", "a_b.internal", "-a.internal", "10.0.0.1", "cluster.local", "a.cluster.local"} {
		if _, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__CLUSTERS__DNS_DOMAIN=" + domain}); err == nil {
			t.Errorf("the domain %s", domain)
		}
	}
}

// Each source sets the port and leaves the rest to the ones before it.
func TestLaterSourcesWin(t *testing.T) {
	dir, run := t.TempDir(), t.TempDir()
	check := func(want string, environ ...string) {
		t.Helper()
		c, _, err := config.Load(dir, run, environ)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.API.Address(); got != want {
			t.Errorf("address %s, want %s", got, want)
		}
	}
	write(t, filepath.Join(run, "auto.conf"), "[API]\nhost = 10.0.0.1\nport = 1001\n")
	check("10.0.0.1:1001")
	write(t, filepath.Join(dir, "ovirt-k8s-service.conf"), "# comment\n; comment\n\n[api]\nPort: 1002\n")
	check("10.0.0.1:1002")
	write(t, filepath.Join(dir, "conf.d", "20-b.conf"), "[API]\nport = 1004\n")
	write(t, filepath.Join(dir, "conf.d", "10-a.conf"), "[API]\nport = 1003\n")
	write(t, filepath.Join(dir, "conf.d", "99-ignored.conf.rpmsave"), "[API]\nport = 9\n")
	check("10.0.0.1:1004")
	check("10.0.0.1:1005", "OVIRT_K8S_SERVICE__API__PORT=1005", "PATH=/bin")
}

func TestDatabase(t *testing.T) {
	c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{
		"OVIRT_K8S_SERVICE__DATABASE__URL=postgresql://u:hunter2@h/db?sslmode=disable",
		"OVIRT_K8S_SERVICE__DATABASE__SECRET_KEY_FILE=/run/secrets/key",
	})
	if err != nil {
		t.Fatal(err)
	}
	d := c.Database
	if d.URL.Reveal() != "postgresql://u:hunter2@h/db?sslmode=disable" || d.SecretKeyFile != "/run/secrets/key" ||
		d.Schema != "ovirt_k8s_service" {
		t.Errorf("%+v", d)
	}
	if strings.Contains(fmt.Sprintf("%+v", c), "hunter2") {
		t.Error("the configuration shows the password")
	}
}

func TestNeighbours(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "ovirt-k8s-service.conf"), "[ENGINE]\nurl = https://engine/ovirt-engine\n"+
		"username = ovks@internal\npassword = hunter2\n[PROVIDER_OVN]\nkeystone-url = https://engine:35357/v2.0\n")
	c, warnings, err := config.Load(dir, t.TempDir(), []string{
		"OVIRT_K8S_SERVICE__AUTOSCALING__URL=http://127.0.0.1:8095",
		"OVIRT_K8S_SERVICE__PROVIDER_OVN__KEYSTONE_URL=https://ovn:35357",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatal(err, warnings)
	}
	if c.Engine.URL != "https://engine/ovirt-engine" || c.Engine.Username != "ovks@internal" ||
		c.Engine.Password.Reveal() != "hunter2" || c.Autoscaling.URL != "http://127.0.0.1:8095" ||
		c.ProviderOVN.KeystoneURL != "https://ovn:35357" {
		t.Errorf("%+v", c)
	}
	for _, wrong := range []string{"engine", "ftp://engine", "https://", "https://user:hunter2@engine", "https://engine?a=b"} {
		_, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__ENGINE__URL=" + wrong})
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", wrong, err)
		}
	}
}

func TestPublicAddress(t *testing.T) {
	load := func(environ ...string) (*config.Config, error) {
		for i := range environ {
			environ[i] = "OVIRT_K8S_SERVICE__" + environ[i]
		}
		c, _, err := config.Load(t.TempDir(), t.TempDir(), environ)
		return c, err
	}
	c, err := load("ENGINE__URL=https://engine.example/ovirt-engine")
	if err != nil || c.API.PublicURL != "https://engine.example/ovirt-k8s-service-api" || c.Autoscaling.Profile != uuid.Nil {
		t.Errorf("%v %+v", err, c)
	}
	profile := uuid.New()
	c, err = load("ENGINE__URL=https://engine.example/ovirt-engine", "API__PUBLIC_URL=https://api.example/x",
		"AUTOSCALING__CLUSTER_CONFIGURATION_PROFILE_ID="+profile.String())
	if err != nil || c.API.PublicURL != "https://api.example/x" || c.Autoscaling.Profile != profile {
		t.Errorf("%v %+v", err, c)
	}
	for _, wrong := range []string{"API__PUBLIC_URL=http://engine", "AUTOSCALING__CLUSTER_CONFIGURATION_PROFILE_ID=x"} {
		if _, err := load(wrong); err == nil {
			t.Errorf("%s is taken", wrong)
		}
	}
	// a key next to the certificate stays where it is
	c.API.PublicCAFile = filepath.Join(t.TempDir(), "ca.pem")
	certificate := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	write(t, c.API.PublicCAFile, "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"+certificate)
	if got, err := c.API.Authorities(); err != nil || got != certificate {
		t.Errorf("%v %q", err, got)
	}
}

func TestUnknownOptionsAreWarnings(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "ovirt-k8s-service.conf"), "[NEW]\npassword = hidden\n")
	_, warnings, err := config.Load(dir, t.TempDir(), []string{"OVIRT_K8S_SERVICE__NEW__TOKEN=hidden"})
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings %v", warnings)
	}
	if strings.Contains(strings.Join(warnings, " "), "hidden") {
		t.Errorf("a warning shows a value: %v", warnings)
	}
}

func TestErrorsNameTheOptionAndHideTheLine(t *testing.T) {
	for content, want := range map[string]string{
		"[API]\nport = 70000\n": "[API] port",
		"[API]\nhost =\n":       "[API] host",
		"port = 1\n":            "line 1",
		"[API\n":                "line 1",
		"[API]\nhunter2\n":      "line 2",
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "ovirt-k8s-service.conf"), content)
		_, _, err := config.Load(dir, t.TempDir(), nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", content, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the line: %v", err)
		}
	}
}

func TestDrainTimeout(t *testing.T) {
	const name = "OVIRT_K8S_SERVICE__NODES__DRAIN_TIMEOUT="
	for value, want := range map[string]time.Duration{"": 15 * time.Minute, "0": 0, "86400": 24 * time.Hour, "86401": -1, "-1": -1, "15m": -1} {
		var environ []string
		if value != "" {
			environ = []string{name + value}
		}
		c, _, err := config.Load(t.TempDir(), t.TempDir(), environ)
		if (err != nil) != (want < 0) || err == nil && c.Nodes.DrainTimeout != want {
			t.Errorf("%q: %v %+v", value, err, c)
		}
	}
}

func TestThinClusterMax(t *testing.T) {
	for value, want := range map[string]int32{"": 10, "1": 1, "1000": 1000, "0": -1, "1001": -1, "many": -1} {
		var environ []string
		if value != "" {
			environ = []string{"OVIRT_K8S_SERVICE__NODES__THIN_CLUSTER_MAX=" + value}
		}
		c, _, err := config.Load(t.TempDir(), t.TempDir(), environ)
		if (err != nil) != (want < 0) || err == nil && c.Nodes.ThinClusterMax != want {
			t.Errorf("%q: %v %+v", value, err, c)
		}
	}
}

func TestBackups(t *testing.T) {
	load := func(environ ...string) (*config.Config, error) {
		c, _, err := config.Load(t.TempDir(), t.TempDir(), environ)
		return c, err
	}
	c, err := load()
	if want := (config.Backups{Directory: "/var/lib/ovirt-k8s-service/backups", Every: 6 * time.Hour, Keep: 12}); err != nil || c.Backups != want {
		t.Errorf("%v %+v", err, c)
	}
	const prefix = "OVIRT_K8S_SERVICE__BACKUPS__"
	c, err = load(prefix+"DIRECTORY=/backups", prefix+"EVERY=0", prefix+"KEEP=1")
	if want := (config.Backups{Directory: "/backups", Keep: 1}); err != nil || c.Backups != want {
		t.Errorf("%v %+v", err, c)
	}
	for _, wrong := range []string{"DIRECTORY=backups", "EVERY=599", "EVERY=604801", "EVERY=daily", "KEEP=0", "KEEP=1001"} {
		if _, err := load(prefix + wrong); err == nil {
			t.Error(wrong)
		}
	}
}

func account(c *config.Config) string {
	username, password := c.ProviderAccount()
	return username + " " + password.Reveal()
}

func TestPasswords(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "engine.secret")
	write(t, file, "hunter2\nnot this\n")
	load := func(environ ...string) (*config.Config, error) {
		for i := range environ {
			environ[i] = "OVIRT_K8S_SERVICE__" + environ[i]
		}
		c, _, err := config.Load(t.TempDir(), t.TempDir(), environ)
		return c, err
	}
	c, err := load("ENGINE__USERNAME=ovks@internal", "ENGINE__PASSWORD_FILE="+file)
	if err != nil || c.Engine.Password.Reveal() != "hunter2" || account(c) != "ovks@internal hunter2" {
		t.Errorf("%+v, %v", c, err)
	}
	c, err = load("ENGINE__USERNAME=ovks@internal", "ENGINE__PASSWORD=other",
		"PROVIDER_OVN__USERNAME=admin@internal", "PROVIDER_OVN__PASSWORD_FILE="+file)
	if err != nil || c.Engine.Password.Reveal() != "other" || account(c) != "admin@internal hunter2" {
		t.Errorf("%+v, %v", c, err)
	}
	empty := filepath.Join(dir, "empty")
	write(t, empty, "\nhunter2\n")
	for _, wrong := range [][]string{
		{"ENGINE__PASSWORD=hunter2", "ENGINE__PASSWORD_FILE=" + file},
		{"ENGINE__PASSWORD_FILE=" + empty},
		{"ENGINE__PASSWORD_FILE=" + filepath.Join(dir, "none")},
		{"PROVIDER_OVN__PASSWORD=hunter2"},
		{"AUTH__ADMIN_ROLE_ID=SuperUser"},
		{"AUTH__ADMIN_ROLE_SCOPE=cluster"},
		{"AUTH__TOKEN_CACHE_SECONDS=-1"},
	} {
		if _, err := load(wrong...); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%v: %v", wrong[0], err)
		}
	}
}

func TestStorageDomains(t *testing.T) {
	for value, want := range map[string][]string{"": nil, " , ": nil, "nfs": {"nfs"}, " nfs, san-1 ,": {"nfs", "san-1"}} {
		c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__VOLUMES__STORAGE_DOMAINS=" + value})
		if err != nil || !slices.Equal(c.Volumes.StorageDomains, want) {
			t.Errorf("%q: %v, %v", value, c, err)
		}
	}
}

func TestDriverImage(t *testing.T) {
	const name = "OVIRT_K8S_SERVICE__VOLUMES__DRIVER_IMAGE="
	for value, right := range map[string]bool{"registry.example.com:5000/csi@sha256:0a": true, "": false, "a b": false} {
		c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{name + value})
		if (err == nil) != right || right && c.Volumes.DriverImage != value {
			t.Errorf("%q: %v, %v", value, c, err)
		}
	}
	if c, _, err := config.Load(t.TempDir(), t.TempDir(), nil); err != nil || c.Volumes.DriverImage != addons.DriverImage {
		t.Errorf("%v, %v", c, err)
	}
}

func TestAutoscaler(t *testing.T) {
	load := func(key, value string) (config.Autoscaler, error) {
		c, _, err := config.Load(t.TempDir(), t.TempDir(), []string{"OVIRT_K8S_SERVICE__CLUSTER_AUTOSCALER__" + key + "=" + value})
		if err != nil {
			return config.Autoscaler{}, err
		}
		return c.Autoscaler, nil
	}
	if a, err := load("SCALE_DOWN_AFTER", "120"); err != nil || a.ScaleDownAfter != 2*time.Minute || a.Program != "/usr/libexec/ovirt-k8s-service/cluster-autoscaler" {
		t.Errorf("%v %+v", err, a)
	}
	for key, value := range map[string]string{"SCALE_DOWN_AFTER": "59", "PROGRAM": "cluster-autoscaler"} {
		if _, err := load(key, value); err == nil {
			t.Errorf("%s=%s is taken", key, value)
		}
	}
}
