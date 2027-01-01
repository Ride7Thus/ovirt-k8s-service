package setup

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
)

const (
	engineConfDir = "/etc/ovirt-engine/engine.conf.d"
	// hostConf has the addresses of a host that is not the one of the engine; libexec/prepare looks
	// for it too
	hostConf  = "30-host.conf"
	engineCA  = "engine-ca.pem"
	publicCA  = "public-ca.pem"
	httpsPort = "443"
)

// separateHost sets the addresses on a host of its own: on the one of the engine they are found at
// every start.
func (s *Setup) separateHost(flags *flag.FlagSet) func(context.Context) error {
	address := flags.String("engine-url", "", "https://<host of the engine>/ovirt-engine")
	caFile := flags.String("engine-ca-file", "", "a copy of /etc/pki/ovirt-engine/ca.pem of the engine; with a certificate of another authority in its Apache, of apache-ca.pem too, in one file")
	public := flags.String("public-host", "", "the name of this host for the nodes and for the engine; by default its host name")
	publicFile := flags.String("public-ca-file", "", "the certificate authorities of the Apache of this host; by default the ones of the engine")
	return func(ctx context.Context) error {
		if s.hostHas(engineConfDir) {
			return errors.New("this is the host of the engine: the service finds the addresses itself")
		}
		if *address == "" || *caFile == "" {
			return errors.New("give --engine-url and --engine-ca-file")
		}
		engine, err := url.Parse(strings.TrimRight(*address, "/"))
		if err != nil || engine.Scheme != "https" || engine.Host == "" || engine.User != nil || engine.Path != "/ovirt-engine" ||
			engine.RawQuery != "" || engine.Fragment != "" {
			return errors.New("--engine-url is not https://<host>/ovirt-engine")
		}
		name := *public
		if name == "" {
			if name, err = os.Hostname(); err != nil {
				return err
			}
		}
		if !strings.Contains(name, ".") || strings.ContainsAny(name, "/@ \r\n") {
			return fmt.Errorf("%q is no full name of a host: give it with --public-host", name)
		}

		for _, file := range []*string{caFile, publicFile} {
			if *file, err = s.given(*file); err != nil {
				return err
			}
		}
		trusted, err := authorities(*caFile)
		if err != nil {
			return fmt.Errorf("--engine-ca-file: %w", err)
		}
		nodes, nodesFile := trusted, filepath.Join(s.PKIDir, engineCA)
		if *publicFile != "" {
			if nodes, err = authorities(*publicFile); err != nil {
				return fmt.Errorf("--public-ca-file: %w", err)
			}
			nodesFile = filepath.Join(s.PKIDir, publicCA)
		}
		if err := answers(ctx, engine.String()+"/api", *caFile); err != nil {
			return fmt.Errorf("the engine: %w", err)
		}
		if err := s.write(filepath.Join(s.PKIDir, engineCA), string(trusted)); err != nil {
			return err
		}
		if *publicFile != "" {
			if err := s.write(nodesFile, string(nodes)); err != nil {
				return err
			}
		}
		if err := s.conf(hostConf, "host",
			"[ENGINE]", "url = "+engine.String(), "ca-file = "+filepath.Join(s.PKIDir, engineCA),
			"[AUTOSCALING]", "url = https://"+engine.Host+"/ovirt-autoscaling-api",
			"[PROVIDER_OVN]", "keystone-url = https://"+net.JoinHostPort(engine.Hostname(), "35357")+"/v2.0",
			"[API]", "public-url = https://"+name+"/ovirt-k8s-service-api", "public-ca-file = "+nodesFile,
		); err != nil {
			return err
		}
		if err := presents(ctx, name, nodes); errors.Is(err, syscall.ECONNREFUSED) {
			s.say("WARNING: nothing answers on port 443 of %s: start its Apache. The nodes ask there for their configuration", name)
		} else if err != nil {
			s.say("WARNING: the nodes would not trust the Apache of this host yet: %v", err)
			s.say("Give it a certificate for %s of an authority in %s", name, nodesFile)
		}
		if *publicFile != "" {
			s.say("ovirt-autoscaling needs these authorities too: put them where its container has them, and set [AUTOSCALING] notification-ca-file")
		}
		return s.finish()
	}
}

// authorities returns the certificates of a file and nothing else of it.
func authorities(path string) ([]byte, error) {
	found, err := config.API{PublicCAFile: path}.Authorities()
	return []byte(found), err
}

// answers tells whether a server is there whose certificate is good. The status does not matter: nobody
// has signed in.
func answers(ctx context.Context, address, caFile string) error {
	web, err := clients.NewHTTP(caFile, clients.Timeout)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil) // #nosec G704 -- the administrator tells the address
	if err != nil {
		return err
	}
	response, err := web.Do(r) // #nosec G704 -- the same
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%s answers %s", address, response.Status)
	}
	return nil
}

// presents tells whether a node would trust the certificate of a host: it knows no other authorities.
func presents(ctx context.Context, host string, trusted []byte) error {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(bytes.TrimSpace(trusted))
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, httpsPort)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dialer := tls.Dialer{Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	connection, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return err
	}
	return connection.Close()
}
