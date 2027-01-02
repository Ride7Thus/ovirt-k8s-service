// Package controller makes the clusters what their users want: it creates the objects in the other
// services, waits for the nodes and deletes everything again. It may be stopped at any moment; the
// next pass finds out what is there and goes on.
package controller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// passTimeout is for one pass over one cluster
	passTimeout = 5 * time.Minute
	// later is the pause while nothing is under way
	later = time.Minute
	// the pause after an error, doubled each time
	firstPause = 5 * time.Second
	maxPause   = 2 * time.Minute
	// settle is how long an object may still appear whose creation got no answer
	settle = 2 * clients.Timeout
)

// Kubernetes is the API of a cluster; *kube.Cluster is it.
type Kubernetes interface {
	Ready(ctx context.Context) error
	Apply(ctx context.Context, manifest []byte) error
	Nodes(ctx context.Context) ([]kube.Node, error)
	DNSReady(ctx context.Context) (bool, error)
	// MoveDNS moves CoreDNS from the control plane to workers, if it is time to
	MoveDNS(ctx context.Context, nodes []kube.Node) (bool, error)
	// SetNames tells CoreDNS the domains of OVN, and whether that is new to it
	SetNames(ctx context.Context, domains []string) (bool, error)
	RevokeToken(ctx context.Context, vm uuid.UUID) error
	SetNode(ctx context.Context, node kube.Node, want kube.NodeSettings) error
	// Drain takes one step at emptying a node and returns the pods that are left
	Drain(ctx context.Context, node kube.Node) ([]string, error)
	DeleteNode(ctx context.Context, name string) error
	// EtcdMembers returns the members of etcd, one for each control plane node
	EtcdMembers(ctx context.Context) ([]etcd.Member, error)
	RemoveEtcdMember(ctx context.Context, member etcd.Member) error
	// SetVersion gives the next control plane nodes their version of Kubernetes
	SetVersion(ctx context.Context, version string) error
	// RemoveDeadNode does so once the volumes of a node without its VM are free, and tells whether it has
	RemoveDeadNode(ctx context.Context, name string) (bool, error)
	// ForgetPods deletes the pods of a control plane node whose VM is gone
	ForgetPods(ctx context.Context, node string) error
	// InstallVolumes creates or changes the driver of the persistent volumes
	InstallVolumes(ctx context.Context, manifest []byte) error
	// InstallGateways gives the cluster the Gateway API and the class of our load balancers
	InstallGateways(ctx context.Context) error
	// Gateways reads what decides about the application load balancers
	Gateways(ctx context.Context) (gateway.Objects, error)
	SetGatewayStatus(ctx context.Context, g *gatewayapi.Gateway) error
	SetRouteStatus(ctx context.Context, r *gatewayapi.HTTPRoute) error
}

// Backups are the files of the backups; *backups.Service has them.
type Backups interface {
	// Forget deletes the ones of a cluster
	Forget(cluster uuid.UUID) error
}

// Settings are the parts of the configuration it needs.
type Settings struct {
	API         config.API
	Autoscaling config.Autoscaling
	Nodes       config.Nodes
	Volumes     config.Volumes
	// Authority is the certificate authority this service proves itself with to the clusters, in PEM
	Authority string
	// Domain is for the names of the VMs of a network that has none; "": it gets none
	Domain string
}

// Controller works on all clusters, on each by itself: one that does not answer is no matter for
// the others.
type Controller struct {
	Store       *store.Store
	Autoscaling *autoscaling.Client
	Engine      *engine.Client
	OVN         *ovn.Client
	// ALB makes the application load balancers; nil: there are none
	ALB      *alb.Client
	Settings Settings
	Logger   *logrus.Logger
	// Backups has the files with the data of the clusters; nil: there are none
	Backups Backups
	// Connect makes the client of the API of a cluster
	Connect func(endpoint string, authorities *pki.Bundle) (Kubernetes, error)

	now    func() time.Time
	settle time.Duration
	// every is how often the list of the clusters is read, soon the pause between two passes over a
	// cluster while something is under way
	every, soon time.Duration
	// started is when this instance became the active one: nothing times out for the time before
	started time.Time

	mu sync.Mutex
	// target is the notification target, once it is known to be right
	target uuid.UUID
	// drivers are the manifests of the volumes the clusters have got since this instance started
	drivers map[uuid.UUID]string
	// classes are the clusters that have got the Gateway API since then
	classes map[uuid.UUID]bool
	// claimed are the clusters whose application load balancers are known to be managed by this service
	claimed map[uuid.UUID]bool

	ages ages
}

// New makes the controller.
func New(database *store.Store, groups *autoscaling.Client, machines *engine.Client, networks *ovn.Client,
	settings Settings, logger *logrus.Logger,
) *Controller {
	return &Controller{
		Store: database, Autoscaling: groups, Engine: machines, OVN: networks, Settings: settings, Logger: logger,
		Connect: func(endpoint string, authorities *pki.Bundle) (Kubernetes, error) {
			return kube.Connect(endpoint, authorities)
		},
		drivers: map[uuid.UUID]string{}, classes: map[uuid.UUID]bool{}, claimed: map[uuid.UUID]bool{},
		now: time.Now, settle: settle, every: 2 * time.Second, soon: 5 * time.Second, started: time.Now(),
	}
}

// job is the work on one cluster.
type job struct {
	status  openapi.ClusterStatus
	touched time.Time
	running bool
	next    time.Time
	pause   time.Duration
}

type result struct {
	id    uuid.UUID
	after time.Duration
	err   error
}

// Run works until ctx is done, and returns when all passes have ended.
func (c *Controller) Run(ctx context.Context) {
	c.begin()
	var passes sync.WaitGroup
	defer passes.Wait()
	jobs, results := map[uuid.UUID]*job{}, make(chan result)
	ticker := time.NewTicker(c.every)
	defer ticker.Stop()
	for {
		clusters, err := c.Store.Clusters(ctx)
		if err != nil && ctx.Err() == nil {
			c.Logger.WithError(err).Warn("the clusters cannot be read")
		}
		for i := range clusters {
			row := &clusters[i]
			j := jobs[row.ID]
			if j == nil {
				j = &job{}
				jobs[row.ID] = j
			}
			touched := time.Time{}
			if row.TouchedAt != nil {
				touched = *row.TouchedAt
			}
			// what a user has asked for does not wait
			if j.running || j.status == row.Status && j.touched.Equal(touched) && c.now().Before(j.next) {
				continue
			}
			j.touched = touched
			if j.status != row.Status {
				j.status, j.pause = row.Status, 0
			}
			j.running = true
			passes.Go(func() {
				start := time.Now()
				after, err := c.Pass(ctx, row.ID)
				metrics.Pass(time.Since(start), err)
				select {
				case results <- result{row.ID, after, err}:
				case <-ctx.Done():
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case r := <-results:
			c.plan(jobs, r)
		case <-ticker.C:
		}
	}
}

// begin forgets what may have changed while another instance was the active one.
func (c *Controller) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started, c.target, c.drivers = c.now(), uuid.Nil, map[uuid.UUID]string{}
	c.classes, c.claimed = map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	c.ages.forget()
}

func (c *Controller) plan(jobs map[uuid.UUID]*job, r result) {
	j := jobs[r.id]
	j.running = false
	if errors.Is(r.err, store.ErrNotFound) {
		delete(jobs, r.id)
		return
	}
	if r.err != nil {
		j.pause = min(max(2*j.pause, firstPause), maxPause)
		j.next = c.now().Add(j.pause)
		c.Logger.WithError(r.err).WithField("cluster", r.id).Warn("a pass over a cluster has failed")
		return
	}
	j.pause, j.next = 0, c.now().Add(r.after)
}

// Pass does what can be done for a cluster now, and tells when to look again. store.ErrNotFound:
// there is no such cluster (any more).
func (c *Controller) Pass(ctx context.Context, id uuid.UUID) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	row, err := c.Store.Cluster(ctx, id)
	if err != nil {
		return 0, err
	}
	p := &pass{Controller: c, cluster: row, log: c.Logger.WithFields(logrus.Fields{"cluster": id, "name": row.Name})}
	resources, err := c.Store.Resources(ctx, id)
	if err != nil {
		return 0, err
	}
	p.resources = resources
	switch row.Status {
	case openapi.ClusterStatusCREATING:
		return p.create(ctx)
	case openapi.ClusterStatusDELETING:
		return p.delete(ctx)
	case openapi.ClusterStatusFAILED:
		return later, p.keep(ctx)
	default:
		return p.look(ctx)
	}
}

// pass is one look at one cluster.
type pass struct {
	*Controller
	cluster   *store.Cluster
	resources []store.Resource
	log       *logrus.Entry
	// busy: something is under way, look again soon
	busy bool
	// entrance is set once it is known, see enter
	entrance *entrance
	// domains are those of the names the cluster has in the DNS of OVN, see nameNodes
	domains []string
}

// marker tells in the other services whose an object is.
func (p *pass) marker() string { return tagCluster + "=" + p.cluster.ID.String() }

// name of an object of the cluster in the other services.
func (p *pass) name(what string) string { return "ovks-" + p.cluster.ShortID + "-" + what }

const (
	tagCluster   = "ovks:cluster-id"
	tagNodeGroup = "ovks:node-group-id"
)
