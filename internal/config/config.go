// Package config reads the settings of the service. Later sources win:
//
//  1. the defaults;
//  2. /run/ovirt-k8s-service/auto.conf, written when the service starts;
//  3. /etc/ovirt-k8s-service/ovirt-k8s-service.conf;
//  4. /etc/ovirt-k8s-service/conf.d/*.conf, in name order;
//  5. environment variables OVIRT_K8S_SERVICE__<SECTION>__<KEY>.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// DefaultDir holds the configuration of the administrator.
	DefaultDir = "/etc/ovirt-k8s-service"
	// DefaultRunDir holds the configuration derived from the engine.
	DefaultRunDir = "/run/ovirt-k8s-service"

	mainFile  = "ovirt-k8s-service.conf"
	envPrefix = "OVIRT_K8S_SERVICE__"
)

// Config is all settings of the service.
type Config struct {
	API         API
	Database    Database
	Engine      Engine
	Autoscaling Autoscaling
	ProviderOVN ProviderOVN
	Logging     Logging
}

// API is where the HTTP API listens.
type API struct {
	Host string
	Port int
}

// Address is the listen address.
func (a API) Address() string { return net.JoinHostPort(a.Host, strconv.Itoa(a.Port)) }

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
}

// Autoscaling is ovirt-autoscaling.
type Autoscaling struct {
	// URL is what comes before /v2
	URL string
}

// ProviderOVN is ovirt-provider-ovn.
type ProviderOVN struct {
	// KeystoneURL is the identity service, which tells the addresses of the others
	KeystoneURL string
}

// Logging is the log of the service.
type Logging struct{ Level string }

type setter func(c *Config, value string) error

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
	"autoscaling/url":           func(c *Config, v string) error { return setURL(&c.Autoscaling.URL, v) },
	"provider_ovn/keystone-url": func(c *Config, v string) error { return setURL(&c.ProviderOVN.KeystoneURL, v) },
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
		API:      API{Host: "127.0.0.1", Port: 8096},
		Database: Database{Schema: "ovirt_k8s_service", SecretKeyFile: filepath.Join(DefaultDir, "secret.key")},
		Logging:  Logging{Level: "info"},
	}
}

// Load reads the files of the two directories and the environment (os.Environ()). Missing
// files are skipped. An unknown option is not an error, so that a downgrade of the service
// still starts; the names of these options are returned as warnings.
func Load(dir, runDir string, environ []string) (*Config, []string, error) {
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
	return c, warnings, nil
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
