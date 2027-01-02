// Command ovks-server is the oVirt Kubernetes Service: it creates Kubernetes clusters in oVirt
// and operates them.
//
//	ovks-server              run the service
//	ovks-server healthcheck  exit with 0 when the service on this host answers
//	ovks-server version      print the version
//	ovks-server setup ...    prepare the host, see internal/setup
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/auth"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/autoscaler"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/backups"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/controller"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/enginelog"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/httpapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/link"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/setup"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

const (
	startTimeout    = time.Minute
	shutdownTimeout = 20 * time.Second
	leaseTTL        = 30 * time.Second
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ovks-server:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
	}
	if command == "setup" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return setup.New().Run(ctx, args[1:])
	}
	if len(args) > 1 {
		return errors.New("too many arguments")
	}
	if command == "version" {
		fmt.Println(version.String("ovks-server"))
		return nil
	}
	if command != "serve" && command != "healthcheck" {
		return fmt.Errorf("unknown command %q (serve, setup, healthcheck, version)", command)
	}

	cfg, warnings, err := config.Load(config.DefaultDir, config.DefaultRunDir, os.Environ())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if command == "healthcheck" {
		return healthcheck(ctx, cfg.API)
	}
	logger, err := logging.New(os.Stdout, cfg.Logging.Level)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		logger.Warn(w)
	}
	return serve(ctx, logger, cfg)
}

func serve(ctx context.Context, logger *logrus.Logger, cfg *config.Config) error {
	services, err := neighbours.New(cfg, logger)
	if err != nil {
		return err
	}
	database, err := openStore(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer database.Close()
	database.ThinClusterMax = cfg.Nodes.ThinClusterMax
	database.BackUpFirst = cfg.Backups.Every > 0
	identity, err := link.LoadIdentity(ctx, database)
	if err != nil {
		return err
	}
	// the connections the control plane VMs have opened: the only way to the APIs of the clusters
	links := link.NewHub(database, logger)
	defer links.Close()
	through := kube.Through(links.Dialer)
	copies := backups.New(database, cfg.Backups, logger)
	copies.Connect = func(endpoint string, authorities *pki.Bundle) (backups.Source, error) {
		return through.Connect(endpoint, authorities)
	}
	started := time.Now()
	options := httpapi.Options{
		Backups: copies,
		Logger:  logger, Started: started, ControllerActive: database.ControllerActive,
		Metrics:  metrics.Handler(database, started, cfg.API.MetricsToken, logger),
		Clusters: database, ThinClusterMax: cfg.Nodes.ThinClusterMax, Neighbours: services, LoadBalancers: services.ALB != nil,
		Authenticators: map[string]httpapi.Authenticator{
			"instanceToken": httpapi.InstanceToken,
			"volumeToken":   httpapi.VolumeToken(database),
			"webhookSignature": httpapi.WebhookSignature(func(ctx context.Context) (secret.Text, error) {
				return database.ServiceSecret(ctx, controller.WebhookSecret)
			}),
		},
	}
	if cfg.Engine.URL != "" {
		web, err := clients.NewHTTP(cfg.Engine.CAFile, clients.Timeout)
		if err != nil {
			return err
		}
		users := auth.New(engine.New(cfg.Engine.URL, "", secret.Text{}, web), cfg.Auth)
		options.Users = users
		for _, scheme := range []string{"userBearer", "userToken"} {
			options.Authenticators[scheme] = httpapi.UserToken(users)
		}
	} else {
		logger.Warn("nobody can use the API: [ENGINE] url is not set")
	}
	if services.Autoscaling != nil && services.Engine != nil {
		nodes := bootstrap.New(database, services.Autoscaling, services.Engine, logger)
		nodes.Backups, nodes.Issue = copies, through.Issue
		options.Nodes = nodes
	}
	if services.Engine != nil {
		options.Volumes = volumes.New(database, services.Engine, cfg.Volumes.StorageDomains)
	}
	handler, err := httpapi.New(options)
	if err != nil {
		return err
	}
	public, clusterSide := httpapi.Split(handler, logger)
	inside := http.NewServeMux()
	inside.Handle(link.Path, links)
	inside.Handle("/", clusterSide)
	server, forClusters := newServer(public, logger), newServer(inside, logger)
	forClusters.TLSConfig = identity.TLS()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.API.Address())
	if err != nil {
		return err
	}
	entrance, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Clusters.Address())
	if err != nil {
		_ = listener.Close()
		return err
	}
	logger.WithFields(logrus.Fields{
		"version": version.Version, "commit": version.Commit, "address": listener.Addr().String(), "for_clusters": entrance.Addr().String(),
	}).Info("started")

	work := []func(context.Context){func(ctx context.Context) { <-ctx.Done() }}
	if services.Engine != nil {
		work = append(work, (&enginelog.Sender{Store: database, Engine: services.Engine, Logger: logger}).Run)
	}
	if services.Autoscaling != nil && services.Engine != nil && services.OVN != nil {
		clusters := controller.New(database, services.Autoscaling, services.Engine, services.OVN,
			controller.Settings{
				API: cfg.API, Autoscaling: cfg.Autoscaling, Nodes: cfg.Nodes, Volumes: cfg.Volumes, Authority: identity.Authority(),
				Domain: cfg.Clusters.DNSDomain,
			}, logger)
		clusters.Backups, clusters.ALB = copies, services.ALB
		clusters.Connect = func(endpoint string, authorities *pki.Bundle) (controller.Kubernetes, error) {
			return through.Connect(endpoint, authorities)
		}
		scaler := autoscaler.New(database, services.Autoscaling, autoscaler.Settings(cfg.Autoscaler), logger)
		scaler.Through, scaler.Serve = through, links.Serve
		work = append(work, clusters.Run, copies.Run, scaler.Run)
	} else {
		logger.Warn("nothing is done for the clusters: a service this one needs is not configured")
	}
	controlling, stopController := context.WithCancel(ctx)
	controllerDone := make(chan struct{})
	go func() {
		defer close(controllerDone)
		lease := &store.Lease{Store: database, Logger: logger, Holder: holder(), TTL: leaseTTL}
		lease.Run(controlling, func(ctx context.Context) {
			var all sync.WaitGroup
			for _, run := range work {
				all.Go(func() { run(ctx) })
			}
			all.Wait()
		})
	}()
	// before the database is closed: the lease is given up in it
	defer func() { stopController(); <-controllerDone }()

	failed := make(chan error, 2)
	go func() { failed <- server.Serve(listener) }()
	go func() { failed <- forClusters.ServeTLS(entrance, "", "") }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	logger.Info("stopping")
	// ctx is done already: the requests in progress get a time of their own
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	// the control plane VMs connect again by themselves
	links.Close()
	return errors.Join(server.Shutdown(stopping), forClusters.Shutdown(stopping))
}

func newServer(handler http.Handler, logger *logrus.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          logging.Standard(logger),
	}
}

// openStore opens the database and brings its tables up to date.
func openStore(ctx context.Context, cfg config.Database) (*store.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	keys, err := seal.Load(cfg.SecretKeyFile)
	if err != nil {
		return nil, err
	}
	database, err := store.Open(ctx, cfg.URL, cfg.Schema, keys)
	if err != nil {
		return nil, err
	}
	if err := database.Migrate(ctx); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// holder names this run of the service in the controller lease.
func holder() string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return host + "/" + uuid.NewString()
}

func healthcheck(ctx context.Context, api config.API) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	url := api.LocalURL() + "/healthz"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, response.Status)
	}
	return nil
}
