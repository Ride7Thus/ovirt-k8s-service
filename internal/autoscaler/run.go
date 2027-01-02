package autoscaler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/autoscaler/protos"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/redact"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// credentialsTTL is how long the certificates of a cluster-autoscaler are valid; renewAfter is when
	// it is started anew with others
	credentialsTTL = 48 * time.Hour
	renewAfter     = 24 * time.Hour
	// provisionTime is how long a new VM has for becoming a node before another node group is tried: longer
	// than the controller waits for it
	provisionTime = 30 * time.Minute
	// requestTimeout is for one request of a cluster-autoscaler: behind some is ovirt-autoscaling
	requestTimeout = 30 * time.Second
	stopTimeout    = 10 * time.Second
	// the pause after a failure, doubled each time
	firstPause = 5 * time.Second
	maxPause   = 5 * time.Minute
	// steady is how long it must run for the failures before to be forgotten
	steady = 10 * time.Minute
	// tellAfter is how many failures in a row make an event: the API of a cluster may be away for a moment
	tellAfter = 4
)

// ClusterSecrets has the certificate authorities of the clusters.
type ClusterSecrets = pki.Secrets

// Settings are the ones of [CLUSTER_AUTOSCALER].
type Settings struct {
	// Program is the path of cluster-autoscaler
	Program string
	// ScaleDownAfter is how long a node is hardly used before it goes
	ScaleDownAfter time.Duration
}

// Runner keeps a cluster-autoscaler running for every cluster that needs one.
type Runner struct {
	Store    Store
	Machines Machines
	Settings Settings
	Logger   *logrus.Logger

	// Through is how the APIs of the clusters are reached; nil: by their addresses
	Through kube.Through
	// Serve passes the connections of a listener on to the API of a cluster; set when Through is
	Serve func(ctx context.Context, listener net.Listener, cluster uuid.UUID)

	// allow gives the cluster-autoscaler its rights in the cluster
	allow func(ctx context.Context, endpoint string, authorities *pki.Bundle) error
	// every is how often the clusters are read
	every, firstPause time.Duration
	// extra arguments, for tests
	extra []string
}

// New makes a runner.
func New(database Store, machines Machines, settings Settings, logger *logrus.Logger) *Runner {
	r := &Runner{Store: database, Machines: machines, Settings: settings, Logger: logger, every: 5 * time.Second, firstPause: firstPause}
	r.allow = func(ctx context.Context, endpoint string, authorities *pki.Bundle) error {
		api, err := r.Through.Connect(endpoint, authorities)
		if err != nil {
			return err
		}
		if err := api.Ready(ctx); err != nil {
			return &awayError{err}
		}
		return api.Apply(ctx, addons.Autoscaler)
	}
	return r
}

// Run works until ctx is done, and returns when all cluster-autoscalers have ended.
func (r *Runner) Run(ctx context.Context) {
	authority, address, stop, err := r.listen(ctx)
	if err != nil {
		r.Logger.WithError(err).Error("no node group can be scaled automatically")
		<-ctx.Done()
		return
	}
	defer stop()
	var all sync.WaitGroup
	defer all.Wait()
	running := map[uuid.UUID]context.CancelFunc{}
	ticker := time.NewTicker(r.every)
	defer ticker.Stop()
	for {
		wanted, err := r.wanted(ctx)
		if err != nil && ctx.Err() == nil {
			r.Logger.WithError(err).Warn("the node groups cannot be read")
		}
		for id, cancel := range running {
			if _, keep := wanted[id]; err == nil && !keep {
				cancel()
				delete(running, id)
			}
		}
		for id, cluster := range wanted {
			if running[id] != nil {
				continue
			}
			one, cancel := context.WithCancel(ctx) // #nosec G118 -- called above, or ctx is done
			running[id] = cancel
			all.Go(func() {
				defer cancel()
				r.keep(one, &process{Runner: r, cluster: cluster, authority: authority, address: address})
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// listen starts the cloud provider on a free port of this host.
func (r *Runner) listen(ctx context.Context) (*authority, string, func(), error) {
	authority, err := newAuthority()
	if err != nil {
		return nil, "", nil, err
	}
	host := net.IPv4(127, 0, 0, 1)
	tls, err := authority.server(host)
	if err != nil {
		return nil, "", nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host.String(), "0"))
	if err != nil {
		return nil, "", nil, err
	}
	server := grpc.NewServer(grpc.Creds(tls))
	protos.RegisterCloudProviderServer(server, &provider{
		store: r.Store, machines: r.Machines, caller: clusterOf, members: map[uuid.UUID]map[uuid.UUID]*protos.NodeGroup{},
	})
	go func() {
		if err := server.Serve(listener); err != nil {
			r.Logger.WithError(err).Error("the cluster-autoscalers get no answers any more")
		}
	}()
	return authority, listener.Addr().String(), server.Stop, nil
}

// wanted are the clusters that work and have a node group whose size follows the pods.
func (r *Runner) wanted(ctx context.Context) (map[uuid.UUID]store.Cluster, error) {
	clusters, err := r.Store.Clusters(ctx)
	if err != nil {
		return nil, err
	}
	working, ids := map[uuid.UUID]store.Cluster{}, []uuid.UUID{}
	for _, c := range clusters {
		if (c.Status == openapi.ClusterStatusACTIVE || c.Status == openapi.ClusterStatusUPDATING) && c.Endpoint != nil {
			working[c.ID] = c
			ids = append(ids, c.ID)
		}
	}
	wanted := map[uuid.UUID]store.Cluster{}
	if len(ids) == 0 {
		return wanted, nil
	}
	groups, err := r.Store.NodeGroups(ctx, ids...)
	if err != nil {
		return nil, err
	}
	for i := range groups {
		if groups[i].Autoscaling && groups[i].Status != openapi.NodeGroupStatusDELETING {
			wanted[groups[i].ClusterID] = working[groups[i].ClusterID]
		}
	}
	return wanted, nil
}

// process is the cluster-autoscaler of a cluster.
type process struct {
	*Runner
	cluster   store.Cluster
	authority *authority
	address   string
}

// awayError tells that the API of the cluster does not answer.
type awayError struct{ error }

// keep starts it again whenever it ends, until ctx is done.
func (r *Runner) keep(ctx context.Context, p *process) {
	log := r.Logger.WithFields(logrus.Fields{"cluster": p.cluster.ID, "name": p.cluster.Name})
	log.Info("a cluster-autoscaler sets the size of node groups")
	defer log.Info("the cluster-autoscaler has ended")
	failures, pause := 0, r.firstPause
	for ctx.Err() == nil {
		started := time.Now()
		err := p.run(ctx, log)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			continue // with new certificates
		}
		var away *awayError
		if errors.As(err, &away) {
			// the cluster itself tells that; an upgrade is no failure
			log.WithError(err).Info("the cluster-autoscaler waits for the API of the cluster")
			select {
			case <-ctx.Done():
			case <-time.After(r.firstPause):
			}
			continue
		}
		if time.Since(started) > steady {
			failures, pause = 0, r.firstPause
		}
		failures++
		log.WithError(err).Warn("the cluster-autoscaler has failed")
		if failures == tellAfter {
			if err := r.Store.AddEvent(ctx, store.Event{
				ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "AutoscalerFailed",
				Message: "The size of the node groups does not follow the pods: " + err.Error(),
			}); err != nil {
				log.WithError(err).Warn("an event cannot be stored")
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause = min(2*pause, maxPause)
	}
}

// run runs it once. It returns nil when it is time for new certificates.
func (p *process) run(ctx context.Context, log *logrus.Entry) error {
	authorities, err := pki.Load(ctx, p.Store, p.cluster.ID)
	if err != nil {
		return err
	}
	if err := p.allow(ctx, *p.cluster.Endpoint, authorities); err != nil {
		return fmt.Errorf("the API of the cluster does not take its rights: %w", err)
	}
	dir, err := os.MkdirTemp("", "ovks-autoscaler-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	limited, cancel := context.WithTimeout(ctx, renewAfter)
	defer cancel()
	server, name, err := p.server(limited)
	if err != nil {
		return err
	}
	arguments, err := p.files(dir, authorities, server, name)
	if err != nil {
		return err
	}

	command := exec.CommandContext(limited, p.Settings.Program, arguments...) // #nosec G204 -- named in the configuration
	// it needs nothing of the environment, where the passwords of this service may be
	command.Env, command.Dir = []string{"HOME=" + dir, "TMPDIR=" + dir}, dir
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = stopTimeout
	reader, writer := io.Pipe()
	command.Stdout, command.Stderr = writer, writer
	last, read := "", make(chan struct{})
	go func() {
		defer close(read)
		last = follow(reader, log)
	}()
	err = command.Run()
	_ = writer.Close()
	<-read
	if limited.Err() != nil {
		return nil
	}
	if err == nil {
		err = errors.New("it has ended by itself")
	}
	if last != "" {
		err = fmt.Errorf("%w: %s", err, last)
	}
	return err
}

// server returns the address of the API of the cluster for the program, and the name in its certificate
// when that is another one. The program can only connect to an address: one of this host leads there.
func (p *process) server(ctx context.Context) (string, string, error) {
	if p.Serve == nil {
		return *p.cluster.Endpoint, "", nil
	}
	endpoint, err := url.Parse(*p.cluster.Endpoint)
	if err != nil {
		return "", "", err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	go p.Serve(ctx, listener, p.cluster.ID)
	return "https://" + listener.Addr().String(), endpoint.Hostname(), nil
}

// files writes what the program reads and returns its arguments.
func (p *process) files(dir string, authorities *pki.Bundle, server, name string) ([]string, error) {
	kubeconfig, err := authorities.AutoscalerKubeconfig(p.cluster.Name, server, name, credentialsTTL)
	if err != nil {
		return nil, err
	}
	public, private, err := p.authority.client(p.cluster.ID, credentialsTTL)
	if err != nil {
		return nil, err
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	for name, content := range map[string]secret.Text{
		"kubeconfig": kubeconfig, "client.crt": secret.New(string(public)), "client.key": secret.New(string(private)),
		"ca.crt": secret.New(string(p.authority.pem)),
		// the paths have no characters that mean something in YAML
		"provider.yaml": secret.New(fmt.Sprintf("address: %q\ncert: %q\nkey: %q\ncacert: %q\ngrpc_timeout: %s\n",
			p.address, path("client.crt"), path("client.key"), path("ca.crt"), requestTimeout)),
	} {
		if err := os.WriteFile(path(name), []byte(content.Reveal()), 0o600); err != nil {
			return nil, err
		}
	}
	return append([]string{
		"--cloud-provider=externalgrpc", "--cloud-config=" + path("provider.yaml"), "--kubeconfig=" + path("kubeconfig"),
		"--cluster-name=" + p.cluster.Name, "--namespace=kube-system",
		// the lease of the controller makes sure that there is one
		"--leader-elect=false",
		// its metrics: a port each, for this host only
		"--address=127.0.0.1:0",
		"--expander=least-waste", "--max-node-provision-time=" + provisionTime.String(),
		"--scale-down-unneeded-time=" + p.Settings.ScaleDownAfter.String(),
		// the nodes are drained the same way when a user makes a node group smaller
		"--skip-nodes-with-local-storage=false",
		"--logtostderr=true", "--v=1",
	}, p.extra...), nil
}

// follow puts the output into the log of the service, and returns the last error in it.
func follow(output io.Reader, log *logrus.Entry) string {
	last := ""
	lines := bufio.NewScanner(output)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		line := redact.Text(lines.Text())
		entry := log.WithField("program", "cluster-autoscaler")
		// klog: the severity is the first letter
		switch {
		case strings.HasPrefix(line, "E") || strings.HasPrefix(line, "F"):
			last = line
			entry.Warn(line)
		case strings.HasPrefix(line, "W"):
			entry.Warn(line)
		default:
			entry.Debug(line)
		}
	}
	// a line too long for the buffer: the program must not wait for a reader
	_, _ = io.Copy(io.Discard, output)
	const most = 500
	if len(last) > most {
		last = strings.ToValidUTF8(last[:most], "") + "…"
	}
	return last
}
