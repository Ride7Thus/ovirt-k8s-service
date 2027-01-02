// Package config reads the settings of the service. Later sources win:
//
//  1. the defaults;
//  2. /run/ovirt-k8s-service/auto.conf, written when the service starts;
//  3. /etc/ovirt-k8s-service/ovirt-k8s-service.conf;
//  4. /etc/ovirt-k8s-service/conf.d/*.conf, in name order;
//  5. environment variables OVIRT_K8S_SERVICE__<SECTION>__<KEY>.
package config

import (
	"bytes"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// DefaultDir holds the configuration of the administrator.
	DefaultDir = "/etc/ovirt-k8s-service"
	// DefaultRunDir holds the configuration derived from the engine.
	DefaultRunDir = "/run/ovirt-k8s-service"
	// DefaultPKIDir holds keys and certificates, laid out like /etc/pki/ovirt-engine.
	DefaultPKIDir = "/etc/pki/ovirt-k8s-service"

	mainFile  = "ovirt-k8s-service.conf"
	envPrefix = "OVIRT_K8S_SERVICE__"
)

// Config is all settings of the service.
type Config struct {
	API         API
	Clusters    Clusters
	Auth        Auth
	Database    Database
	Engine      Engine
	Autoscaling Autoscaling
	ProviderOVN ProviderOVN
	ALB         ALB
	Nodes       Nodes
	Volumes     Volumes
	Autoscaler  Autoscaler
	Backups     Backups
	Logging     Logging
}

// API is where the HTTP API listens and how others reach it.
type API struct {
	Host string
	Port int
	// PublicURL is the address of the API for the users and for ovirt-autoscaling; by default the
	// one behind the Apache of the engine
	PublicURL string
	// PublicCAFile has the certificate authorities of PublicURL
	PublicCAFile string
	// MetricsToken is asked for by GET /metrics; not set: that is open
	MetricsToken secret.Text
}

// Authorities returns the certificates of PublicCAFile and nothing else of it.
func (a API) Authorities() (string, error) {
	data, err := os.ReadFile(a.PublicCAFile) // #nosec G304 -- named in the configuration
	if err != nil {
		return "", err
	}
	var certificates bytes.Buffer
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			if err := pem.Encode(&certificates, &pem.Block{Type: block.Type, Bytes: block.Bytes}); err != nil {
				return "", err
			}
		}
	}
	if certificates.Len() == 0 {
		return "", fmt.Errorf("%s has no certificate", a.PublicCAFile)
	}
	return certificates.String(), nil
}

// Address is the listen address.
func (a API) Address() string { return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) }

// LocalURL is the address of the API for programs of this host.
func (a API) LocalURL() string {
	host := a.Host
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(a.Port))
}

// Clusters is where the service listens for the VMs of the clusters. The hosts of oVirt pass their
// connections on to it.
type Clusters struct {
	// Host is "" for all addresses of this host
	Host string
	Port int
	// DNSDomain is for the names of the VMs in the networks of the clusters that have no domain; "": they get none
	DNSDomain string
}

// Address is the listen address.
func (c Clusters) Address() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// Auth tells who may use the API.
type Auth struct {
	// RoleID is the role of the engine a user must have
	RoleID string
	// AnyObject: on any object, not only on the whole system
	AnyObject bool
	// CacheTime is how long a user is let in without asking the engine again
	CacheTime time.Duration
}

// Database is where the service keeps its state.
type Database struct {
	// URL has the password
	URL    secret.Text
	Schema string
	// SecretKeyFile has the keys of the secrets in the database
	SecretKeyFile string
}

// Engine is the oVirt engine and the account of the service in it, which ovirt-autoscaling and
// ovirt-provider-ovn accept too.
type Engine struct {
	// URL is https://<host>/ovirt-engine
	URL string
	// CAFile has the certificate authorities of the three services; "": the ones of the system
	CAFile   string
	Username string
	Password secret.Text
	// PasswordFile has the password in its first line
	PasswordFile string
}

// Autoscaling is ovirt-autoscaling.
type Autoscaling struct {
	// URL is what comes before /v2
	URL string
	// Profile is the cluster configuration profile the groups get, a UUID
	Profile uuid.UUID
	// NotificationCAFile has the certificate authorities of API.PublicURL where ovirt-autoscaling
	// runs: its container has files of its own
	NotificationCAFile string
}

// ProviderOVN is ovirt-provider-ovn.
type ProviderOVN struct {
	// KeystoneURL is the identity service, which tells the addresses of the others
	KeystoneURL string
	// Username and Password are the account for it; without them the one of Engine
	Username     string
	Password     secret.Text
	PasswordFile string
}

// Nodes is how the nodes of the clusters are treated.
type Nodes struct {
	// DrainTimeout is how long the pods of a node that leaves have for moving
	DrainTimeout time.Duration
	// ThinClusterMax is how many workers a cluster with one control plane node can have
	ThinClusterMax int32
}

// Volumes are the persistent volumes of the clusters.
type Volumes struct {
	// StorageDomains are the names of the ones they may be in; none: there are no volumes
	StorageDomains []string
	// DriverImage is the ovirt-csi-driver of the clusters
	DriverImage string
}

// Autoscaler is the cluster-autoscaler, one process for each cluster that needs it.
type Autoscaler struct {
	Program string
	// ScaleDownAfter is how long a node is hardly used before it goes
	ScaleDownAfter time.Duration
}

// Backups are the ones of the data of the clusters.
type Backups struct {
	Directory string
	// Every is the time between two of a cluster; 0: none are made
	Every time.Duration
	// Keep is how many a cluster has
	Keep int
}

// ALB is ovirt-loadbalancing-provider, which makes the application load balancers of the clusters. It is used with the
// account of [ENGINE].
type ALB struct {
	// URL is the address before /v1 and /v2; "": a Gateway in a cluster gets no load balancer
	URL string
}

// Logging is the log of the service.
type Logging struct{ Level string }

type setter func(c *Config, value string) error

// domain has at least two labels, the last one not a number.
var domain = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// settings maps "section/key" to the field it sets.
var settings = map[string]setter{
	"api/host": func(c *Config, v string) error {
		if v == "" {
			return errors.New("must not be empty")
		}
		c.API.Host = v
		return nil
	},
	"api/port": func(c *Config, v string) error {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("must be a port number, 1..65535")
		}
		c.API.Port = port
		return nil
	},
	"clusters/host": func(c *Config, v string) error {
		c.Clusters.Host = v
		return nil
	},
	"clusters/port": func(c *Config, v string) error {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("must be a port number, 1..65535")
		}
		c.Clusters.Port = port
		return nil
	},
	"clusters/dns-domain": func(c *Config, v string) error {
		v = strings.ToLower(strings.TrimSuffix(v, "."))
		if v != "" && (len(v) > 200 || !domain.MatchString(v)) {
			return errors.New("must be a domain, as ovks.internal")
		}
		if v == "cluster.local" || strings.HasSuffix(v, ".cluster.local") {
			return errors.New("must not be cluster.local, the domain of the services inside of every cluster")
		}
		c.Clusters.DNSDomain = v
		return nil
	},
	"api/public-url": func(c *Config, v string) error {
		if v != "" && !strings.HasPrefix(v, "https://") {
			return errors.New("must be https://<host>/<path>: the certificates of the clusters go this way")
		}
		return setURL(&c.API.PublicURL, v)
	},
	"api/public-ca-file": func(c *Config, v string) error {
		c.API.PublicCAFile = v
		return nil
	},
	"api/metrics-token": func(c *Config, v string) error {
		c.API.MetricsToken = secret.New(v)
		return nil
	},
	"auth/admin-role-id": func(c *Config, v string) error {
		id, err := uuid.Parse(v)
		if err != nil {
			return errors.New("must be a UUID")
		}
		c.Auth.RoleID = id.String()
		return nil
	},
	"auth/admin-role-scope": func(c *Config, v string) error {
		if v != "system" && v != "any" {
			return errors.New("must be system or any")
		}
		c.Auth.AnyObject = v == "any"
		return nil
	},
	"auth/token-cache-seconds": func(c *Config, v string) error {
		seconds, err := strconv.Atoi(v)
		if err != nil || seconds < 0 || seconds > 3600 {
			return errors.New("must be a number of seconds, 0..3600")
		}
		c.Auth.CacheTime = time.Duration(seconds) * time.Second
		return nil
	},
	"database/url": func(c *Config, v string) error {
		c.Database.URL = secret.New(v)
		return nil
	},
	"database/schema": func(c *Config, v string) error {
		c.Database.Schema = v
		return nil
	},
	"database/secret-key-file": func(c *Config, v string) error {
		c.Database.SecretKeyFile = v
		return nil
	},
	"engine/url": func(c *Config, v string) error { return setURL(&c.Engine.URL, v) },
	"engine/ca-file": func(c *Config, v string) error {
		c.Engine.CAFile = v
		return nil
	},
	"engine/username": func(c *Config, v string) error {
		c.Engine.Username = v
		return nil
	},
	"engine/password": func(c *Config, v string) error {
		c.Engine.Password = secret.New(v)
		return nil
	},
	"engine/password-file": func(c *Config, v string) error {
		c.Engine.PasswordFile = v
		return nil
	},
	"autoscaling/url": func(c *Config, v string) error { return setURL(&c.Autoscaling.URL, v) },
	"autoscaling/cluster-configuration-profile-id": func(c *Config, v string) error {
		if v == "" {
			c.Autoscaling.Profile = uuid.Nil
			return nil
		}
		id, err := uuid.Parse(v)
		if err != nil {
			return errors.New("must be a UUID")
		}
		c.Autoscaling.Profile = id
		return nil
	},
	"autoscaling/notification-ca-file": func(c *Config, v string) error {
		c.Autoscaling.NotificationCAFile = v
		return nil
	},
	"provider_ovn/keystone-url": func(c *Config, v string) error { return setURL(&c.ProviderOVN.KeystoneURL, v) },
	"provider_ovn/username": func(c *Config, v string) error {
		c.ProviderOVN.Username = v
		return nil
	},
	"provider_ovn/password": func(c *Config, v string) error {
		c.ProviderOVN.Password = secret.New(v)
		return nil
	},
	"provider_ovn/password-file": func(c *Config, v string) error {
		c.ProviderOVN.PasswordFile = v
		return nil
	},
	"alb/url": func(c *Config, v string) error { return setURL(&c.ALB.URL, v) },
	"nodes/drain-timeout": func(c *Config, v string) error {
		seconds, err := strconv.Atoi(v)
		if err != nil || seconds < 0 || seconds > 86400 {
			return errors.New("must be a number of seconds, 0..86400")
		}
		c.Nodes.DrainTimeout = time.Duration(seconds) * time.Second
		return nil
	},
	"nodes/thin-cluster-max": func(c *Config, v string) error {
		number, err := strconv.ParseInt(v, 10, 32)
		if err != nil || number < 1 || number > 1000 {
			return errors.New("must be a number of nodes, 1..1000")
		}
		c.Nodes.ThinClusterMax = int32(number)
		return nil
	},
	"volumes/storage-domains": func(c *Config, v string) error {
		c.Volumes.StorageDomains = nil
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				c.Volumes.StorageDomains = append(c.Volumes.StorageDomains, name)
			}
		}
		return nil
	},
	"volumes/driver-image": func(c *Config, v string) error {
		if v == "" || strings.ContainsAny(v, " \t\"") {
			return errors.New("must be the name of a container image")
		}
		c.Volumes.DriverImage = v
		return nil
	},
	"cluster_autoscaler/program": func(c *Config, v string) error {
		if !filepath.IsAbs(v) {
			return errors.New("must be an absolute path")
		}
		c.Autoscaler.Program = v
		return nil
	},
	"cluster_autoscaler/scale-down-after": func(c *Config, v string) error {
		seconds, err := strconv.Atoi(v)
		if err != nil || seconds < 60 || seconds > 86400 {
			return errors.New("must be a number of seconds, 60..86400")
		}
		c.Autoscaler.ScaleDownAfter = time.Duration(seconds) * time.Second
		return nil
	},
	"backups/directory": func(c *Config, v string) error {
		if !filepath.IsAbs(v) {
			return errors.New("must be an absolute path")
		}
		c.Backups.Directory = v
		return nil
	},
	"backups/every": func(c *Config, v string) error {
		seconds, err := strconv.Atoi(v)
		if err != nil || seconds != 0 && (seconds < 600 || seconds > 604800) {
			return errors.New("must be a number of seconds, 600..604800, or 0 for no backups")
		}
		c.Backups.Every = time.Duration(seconds) * time.Second
		return nil
	},
	"backups/keep": func(c *Config, v string) error {
		number, err := strconv.Atoi(v)
		if err != nil || number < 1 || number > 1000 {
			return errors.New("must be a number of backups, 1..1000")
		}
		c.Backups.Keep = number
		return nil
	},
	"logging/level": func(c *Config, v string) error {
		c.Logging.Level = v
		return nil
	},
}

// setURL takes the address of a service, or "" for none.
func setURL(field *string, value string) error {
	if value != "" {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("must be an address like https://<host>/<path>")
		}
	}
	*field = value
	return nil
}

func defaults() *Config {
	return &Config{
		// behind the Apache of the engine at /ovirt-k8s-service-api/
		API:      API{Host: "127.0.0.1", Port: 8096, PublicCAFile: "/etc/pki/ovirt-engine/apache-ca.pem"},
		Clusters: Clusters{Port: 9443, DNSDomain: "ovks.internal"},
		// SuperUser
		Auth: Auth{RoleID: "00000000-0000-0000-0000-000000000001", CacheTime: time.Minute},
		// the copy of the CA of the engine that ovirt-autoscaling makes for itself
		Autoscaling: Autoscaling{NotificationCAFile: "/run/ovirt-autoscaling/ca.pem"},
		Database:    Database{Schema: "ovirt_k8s_service", SecretKeyFile: filepath.Join(DefaultPKIDir, "keys", "secret.key")},
		Logging:     Logging{Level: "info"},
		Nodes:       Nodes{DrainTimeout: 15 * time.Minute, ThinClusterMax: 10},
		Volumes:     Volumes{DriverImage: addons.DriverImage},
		Autoscaler:  Autoscaler{Program: "/usr/libexec/ovirt-k8s-service/cluster-autoscaler", ScaleDownAfter: 10 * time.Minute},
		Backups:     Backups{Directory: "/var/lib/ovirt-k8s-service/backups", Every: 6 * time.Hour, Keep: 12},
	}
}

// Load reads the files of the two directories and the environment (os.Environ()). Missing
// files are skipped. An unknown option is not an error, so that a downgrade of the service
// still starts; the names of these options are returned as warnings.
func Load(dir, runDir string, environ []string) (*Config, []string, error) {
	c, warnings, err := Read(dir, runDir, environ)
	if err != nil {
		return nil, nil, err
	}
	if err := readPassword("ENGINE", &c.Engine.Password, c.Engine.PasswordFile); err != nil {
		return nil, nil, err
	}
	if err := readPassword("PROVIDER_OVN", &c.ProviderOVN.Password, c.ProviderOVN.PasswordFile); err != nil {
		return nil, nil, err
	}
	if c.ProviderOVN.Username == "" && c.ProviderOVN.Password.IsSet() {
		return nil, nil, errors.New("[PROVIDER_OVN] has a password and no username")
	}
	return c, warnings, nil
}

// Read is Load without the password files, for the setup: it writes them.
func Read(dir, runDir string, environ []string) (*Config, []string, error) {
	c := defaults()
	var warnings []string

	files := []string{filepath.Join(runDir, "auto.conf"), filepath.Join(dir, mainFile)}
	dropIns, err := filepath.Glob(filepath.Join(dir, "conf.d", "*.conf"))
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(dropIns)
	for _, path := range append(files, dropIns...) {
		options, err := readFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, o := range options {
			name := fmt.Sprintf("[%s] %s", strings.ToUpper(o.section), o.key)
			set, known := settings[o.section+"/"+o.key]
			if !known {
				warnings = append(warnings, fmt.Sprintf("%s: unknown option %s is ignored", path, name))
				continue
			}
			if err := set(c, o.value); err != nil {
				return nil, nil, fmt.Errorf("%s: %s: %w", path, name, err)
			}
		}
	}

	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		rest, ours := strings.CutPrefix(name, envPrefix)
		if !ours {
			continue
		}
		section, key, _ := strings.Cut(strings.ToLower(rest), "__")
		set, known := settings[section+"/"+strings.ReplaceAll(key, "_", "-")]
		if !known {
			warnings = append(warnings, fmt.Sprintf("unknown environment variable %s is ignored", name))
			continue
		}
		if err := set(c, strings.TrimSpace(value)); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if engine, err := url.Parse(c.Engine.URL); err == nil && c.API.PublicURL == "" && engine.Host != "" {
		c.API.PublicURL = "https://" + engine.Host + "/ovirt-k8s-service-api"
	}
	return c, warnings, nil
}

// ProviderAccount is the account for ovirt-provider-ovn: its own, or the one of the engine.
func (c *Config) ProviderAccount() (username string, password secret.Text) {
	if c.ProviderOVN.Username != "" {
		return c.ProviderOVN.Username, c.ProviderOVN.Password
	}
	return c.Engine.Username, c.Engine.Password
}

// readPassword reads the first line of a password file, if there is one.
func readPassword(section string, password *secret.Text, path string) error {
	if path == "" {
		return nil
	}
	if password.IsSet() {
		return fmt.Errorf("[%s] password and password-file are both set: remove one", section)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- named in the configuration
	if err != nil {
		return fmt.Errorf("[%s] password-file: %w", section, err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	if line = strings.TrimSpace(line); line == "" {
		return fmt.Errorf("[%s] password-file: the first line of %s is empty", section, path)
	}
	*password = secret.New(line)
	return nil
}

func readFile(path string) ([]option, error) {
	f, err := os.Open(path) // #nosec G304 -- the configuration files of the service
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseINI(f)
}
