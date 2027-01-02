// Package neighbours has the clients of the services this one works with, and tells whether they
// can be used.
package neighbours

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
)

const (
	// checkTimeout is for all services together: they are asked at the same time.
	checkTimeout = 5 * time.Second
	// checkEvery is how long GET /v1/info tells the last result.
	checkEvery = 30 * time.Second
)

// Neighbours are the clients. One is nil when the configuration does not have what it needs.
type Neighbours struct {
	Engine      *engine.Client
	Autoscaling *autoscaling.Client
	OVN         *ovn.Client
	// ALB makes the application load balancers. The clusters work without it
	ALB *alb.Client

	cfg    *config.Config
	logger *logrus.Logger
	// missing tells by the service what the configuration lacks
	missing map[string]string

	mu      sync.Mutex
	last    []openapi.Dependency
	checked time.Time
	logged  map[string]string
}

// New makes the clients. The services do not have to be there yet, nor to be configured.
func New(cfg *config.Config, logger *logrus.Logger) (*Neighbours, error) {
	web, err := clients.NewHTTP(cfg.Engine.CAFile, clients.Timeout)
	if err != nil {
		return nil, fmt.Errorf("[ENGINE] ca-file: %w", err)
	}
	n := &Neighbours{cfg: cfg, logger: logger, missing: map[string]string{}, logged: map[string]string{}}
	account := ""
	if cfg.Engine.Username == "" || !cfg.Engine.Password.IsSet() {
		account = "[ENGINE] username and password are not set"
	}
	if cfg.Engine.URL == "" {
		n.missing[engine.Name] = "[ENGINE] url is not set"
	}
	n.missing[engine.Name] = cmp.Or(n.missing[engine.Name], account)
	if n.missing[engine.Name] == "" {
		n.Engine = engine.New(cfg.Engine.URL, cfg.Engine.Username, cfg.Engine.Password, web)
	}

	n.missing[autoscaling.Name] = n.missing[engine.Name]
	if cfg.Autoscaling.URL == "" {
		n.missing[autoscaling.Name] = "[AUTOSCALING] url is not set"
	}
	if n.missing[autoscaling.Name] == "" {
		if n.Autoscaling, err = autoscaling.New(cfg.Autoscaling.URL, n.Engine.Token(), web); err != nil {
			return nil, fmt.Errorf("[AUTOSCALING] url: %w", err)
		}
	}

	username, password := cfg.ProviderAccount()
	if username == "" || !password.IsSet() {
		n.missing[ovn.Name] = cmp.Or(account, "[PROVIDER_OVN] password is not set")
	}
	if cfg.ProviderOVN.KeystoneURL == "" {
		n.missing[ovn.Name] = "[PROVIDER_OVN] keystone-url is not set"
	}
	if n.missing[ovn.Name] == "" {
		n.OVN = ovn.New(cfg.ProviderOVN.KeystoneURL, username, password, web)
	}
	if cfg.ALB.URL != "" && n.Engine != nil {
		n.ALB = alb.New(cfg.ALB.URL, n.Engine.Token(), web)
	}
	return n, nil
}

// Dependencies tells how the services are, as of the last half minute.
func (n *Neighbours) Dependencies() []openapi.Dependency {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.last == nil || time.Since(n.checked) >= checkEvery {
		n.check()
	}
	return n.last
}

// Ready tells why no cluster can be created now, nil when it can. It asks the services again.
func (n *Neighbours) Ready() error {
	if n.cfg.Autoscaling.Profile == uuid.Nil {
		return errors.New("no cluster can be created: [AUTOSCALING] cluster-configuration-profile-id is not set")
	}
	if _, err := n.cfg.API.Authorities(); err != nil {
		return fmt.Errorf("no cluster can be created: [API] public-ca-file: %w", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.check()
	for _, d := range n.last {
		// the clusters work without application load balancers
		if d.State != openapi.DependencyStateOk && d.Name != openapi.DependencyNameLoadbalancing {
			return fmt.Errorf("no cluster can be created: %s: %s", d.Name, *d.Message)
		}
	}
	return nil
}

// check asks all services, with the lock. The context is not the one of a request: its result is
// for the next ones too.
func (n *Neighbours) check() {
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	type service struct {
		name  openapi.DependencyName
		least string
		// version returns "" when the service does not tell it
		version func(context.Context) (string, error)
	}
	services := []service{
		{openapi.DependencyNameAutoscaling, autoscaling.MinVersion, func(ctx context.Context) (string, error) {
			return n.Autoscaling.CheckVersion(ctx)
		}},
		{openapi.DependencyNameProviderOvn, "", func(ctx context.Context) (string, error) {
			return "", n.OVN.Check(ctx)
		}},
		{openapi.DependencyNameEngine, "", func(ctx context.Context) (string, error) {
			return n.Engine.Version(ctx)
		}},
	}
	if n.cfg.ALB.URL != "" {
		n.missing[alb.Name] = n.missing[engine.Name]
		services = append(services, service{openapi.DependencyNameLoadbalancing, "", func(ctx context.Context) (string, error) {
			return "", n.ALB.Check(ctx)
		}})
	}
	result, errs := make([]openapi.Dependency, len(services)), make([]error, len(services))
	var wait sync.WaitGroup
	for i, service := range services {
		result[i] = openapi.Dependency{Name: service.name, MinVersion: optional(service.least)}
		if missing := n.missing[string(service.name)]; missing != "" {
			errs[i] = errors.New(missing)
			result[i].State, result[i].Message = openapi.DependencyStateUnavailable, &missing
			continue
		}
		wait.Go(func() {
			version, err := service.version(ctx)
			result[i].Version, errs[i] = optional(version), err
			result[i].State, result[i].Message = judge(err)
		})
	}
	wait.Wait()
	for i := range services {
		n.log(string(services[i].name), errs[i])
	}
	n.last, n.checked = result, time.Now()
}

func optional(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// judge makes the state and the message from an error. Anybody may read them: the details, with
// the addresses, are in the log only.
func judge(err error) (openapi.DependencyState, *string) {
	var old *autoscaling.VersionError
	var refusal *clients.Error
	message := "does not answer"
	switch {
	case err == nil:
		return openapi.DependencyStateOk, nil
	case errors.As(err, &old):
		message = old.Error()
		return openapi.DependencyStateTooOld, &message
	case errors.As(err, &refusal):
		message = fmt.Sprintf("answers with the error %d", refusal.Status)
		if refusal.Status == http.StatusUnauthorized || refusal.Status == http.StatusForbidden {
			message = "does not accept the account of the service"
		}
	}
	return openapi.DependencyStateUnavailable, &message
}

// log tells the changes, not every check.
func (n *Neighbours) log(service string, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	before, known := n.logged[service]
	n.logged[service] = text
	entry := n.logger.WithField("service", service)
	switch {
	case known && before == text:
	case err != nil:
		entry.WithError(err).Warn("a service cannot be used")
	default:
		entry.Info("a service can be used")
	}
}
