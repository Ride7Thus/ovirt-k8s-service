package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

// world is the neighbouring services, the clusters in them and a controller that can be killed.
type world struct {
	db          *storetest.DB
	engine      *fake.Engine
	ovn         *fake.OVN
	autoscaling *fake.Autoscaling
	groups      *autoscaling.Client
	account     *engine.Client
	networks    *ovn.Client
	settings    Settings
	// balancers is for the clusters with application load balancers, or nil
	balancers *alb.Client
	logs      *logBuffer

	network, subnet, external string
	profile, template         uuid.UUID
	// os is that of the new clusters
	os string

	death death

	mu   sync.Mutex
	apis map[string]*api
	// broken are the VMs whose kubeadm fails
	broken map[uuid.UUID]bool
	played map[uuid.UUID]bool
	breaks int
	// launched counts the members of etcd there have been
	launched uint64
	// masters is the size of the control plane of the new clusters, 0 for one
	masters int32
	// silent: no worker asks for its configuration
	silent bool
	// messages are the paths and events ovirt-autoscaling has sent
	messages []string
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// death ends the controller at one of its calls to another service.
type death struct {
	mu sync.Mutex
	// left is how many calls it lives; 0 is for ever
	left int
	// after: the service still carries out the last call
	after bool
	kill  context.CancelFunc
}

var errKilled = errors.New("the controller was killed")

func (d *death) call(send func() error) error {
	d.mu.Lock()
	last := false
	if d.left > 0 {
		d.left--
		last = d.left == 0
	}
	kill, after := d.kill, d.after
	d.mu.Unlock()
	if !last {
		return send()
	}
	if after {
		_ = send()
	}
	kill()
	return errKilled
}

type mortal struct {
	http.RoundTripper
	death *death
}

func (m mortal) RoundTrip(r *http.Request) (response *http.Response, err error) {
	if killed := m.death.call(func() error {
		response, err = m.RoundTripper.RoundTrip(r) //nolint:bodyclose // the client does it
		if response != nil {
			// carried out, not only sent
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			response.Body = io.NopCloser(strings.NewReader(string(body)))
		}
		return err
	}); errors.Is(killed, errKilled) {
		return nil, killed
	}
	return response, err
}

// api is the Kubernetes of one cluster.
type api struct {
	world    *world
	endpoint string
	down     bool
	// hangs until the context is done
	hangs   bool
	applied []string
	// volumes are the manifests of the driver of the volumes, every time it was installed
	volumes []string
	revoked []uuid.UUID
	// workers are the names of the objects of the nodes: they stay when the VM is gone
	workers map[uuid.UUID]string
	// pods do not leave the node of a VM
	pods    map[uuid.UUID][]string
	drained map[uuid.UUID]bool
	// holds are the dead nodes that still have volumes, asked the ones to be removed
	holds map[string]bool
	// silent are the VMs whose kubelet does not report
	silent map[uuid.UUID]bool
	asked  []string
	// masters are the control plane nodes there have been, by their VMs
	masters  map[uuid.UUID]string
	settings map[uuid.UUID]kube.NodeSettings
	// members of etcd, one for each of several control plane nodes
	members []etcd.Member
	// version is the one of the next control plane nodes
	version string
	// harm is what would have cost the cluster its etcd
	harm []string
	// stale are the control plane nodes that the data of a backup still has pods of
	stale map[string]bool
	// gateways are the objects of the Gateway API, installed how often the cluster was given it
	gateways  gateway.Objects
	installed int
	// domains are the ones CoreDNS knows
	domains []string
}

func (a *api) call(ctx context.Context, do func() error) error {
	return a.world.death.call(func() error {
		a.world.mu.Lock()
		hangs, down := a.hangs, a.down
		a.world.mu.Unlock()
		if hangs {
			<-ctx.Done()
			return ctx.Err()
		}
		if down || ctx.Err() != nil {
			return errors.New("connection refused")
		}
		return do()
	})
}

func (a *api) Ready(ctx context.Context) error {
	return a.call(ctx, func() error {
		nodes, err := a.world.serving(ctx, a.endpoint)
		if err == nil && len(nodes) == 0 {
			err = errors.New("connection refused")
		}
		if err != nil {
			return err
		}
		fine, err := a.quorum(ctx, 0)
		if err == nil && !fine {
			err = errors.New("etcd has no leader")
		}
		return err
	})
}

// quorum tells whether etcd works, with one member less for removed; 0 for none.
func (a *api) quorum(ctx context.Context, removed uint64) (bool, error) {
	clusters, err := a.world.db.Clusters(ctx)
	if err != nil {
		return false, err
	}
	running := map[string]bool{}
	for _, c := range clusters {
		if c.Endpoint == nil || *c.Endpoint != a.endpoint {
			continue
		}
		nodes, err := a.world.db.Nodes(ctx, c.ID)
		if err != nil {
			return false, err
		}
		for _, n := range nodes {
			running[n.Name] = a.world.engine.Runs(n.VMID.String())
		}
	}
	voters, working := 0, 0
	a.world.mu.Lock()
	defer a.world.mu.Unlock()
	for _, m := range a.members {
		if m.Learner || m.ID == removed {
			continue
		}
		voters++
		if running[m.Name] {
			working++
		}
	}
	return working >= voters/2+1 || len(a.members) == 0, nil
}

func (a *api) EtcdMembers(ctx context.Context) (members []etcd.Member, err error) {
	return members, a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		members = slices.Clone(a.members)
		return nil
	})
}

func (a *api) RemoveEtcdMember(ctx context.Context, member etcd.Member) error {
	return a.call(ctx, func() error {
		fine, err := a.quorum(ctx, member.ID)
		if err != nil {
			return err
		}
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		if !fine {
			a.harm = append(a.harm, "the removal of "+member.Name)
		}
		a.members = slices.DeleteFunc(a.members, func(m etcd.Member) bool { return m.ID == member.ID })
		return nil
	})
}

func (a *api) SetVersion(ctx context.Context, version string) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		a.version = version
		return nil
	})
}

func (a *api) Apply(ctx context.Context, manifest []byte) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		if text := string(manifest); !slices.Contains(a.applied, text) {
			a.applied = append(a.applied, text)
		}
		return nil
	})
}

func (a *api) InstallVolumes(ctx context.Context, manifest []byte) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		a.volumes = append(a.volumes, string(manifest))
		return nil
	})
}

func (a *api) InstallGateways(ctx context.Context) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		a.installed++
		return nil
	})
}

// Gateways gives copies, as a real API does.
func (a *api) Gateways(ctx context.Context) (o gateway.Objects, err error) {
	return o, a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		o.Services, o.Secrets = maps.Clone(a.gateways.Services), maps.Clone(a.gateways.Secrets)
		for i := range a.gateways.Gateways {
			o.Gateways = append(o.Gateways, *a.gateways.Gateways[i].DeepCopy())
		}
		for i := range a.gateways.Routes {
			o.Routes = append(o.Routes, *a.gateways.Routes[i].DeepCopy())
		}
		return nil
	})
}

func (a *api) SetGatewayStatus(ctx context.Context, g *gatewayapi.Gateway) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		for i := range a.gateways.Gateways {
			if a.gateways.Gateways[i].UID == g.UID {
				a.gateways.Gateways[i].Status = g.Status
			}
		}
		return nil
	})
}

func (a *api) SetRouteStatus(ctx context.Context, r *gatewayapi.HTTPRoute) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		for i := range a.gateways.Routes {
			if a.gateways.Routes[i].Name == r.Name {
				a.gateways.Routes[i].Status = r.Status
			}
		}
		return nil
	})
}

func (a *api) Nodes(ctx context.Context) (nodes []kube.Node, err error) {
	return nodes, a.call(ctx, func() error {
		running, err := a.world.serving(ctx, a.endpoint)
		if err == nil && a.several() {
			running, err = a.world.joined(ctx, a.endpoint)
		}
		for _, n := range running {
			nodes = append(nodes, kube.Node{
				Name: n.Name, VM: n.VMID, KubeletVersion: "v1.37.4", InternalIP: "10.0.0.20",
				Ready: slices.Contains(a.applied, string(addons.Network)) && !a.silent[n.VMID], ControlPlane: true,
			})
		}
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		now := map[uuid.UUID]bool{}
		for _, n := range running {
			a.masters[n.VMID], now[n.VMID] = n.Name, true
		}
		for vm, name := range a.masters {
			if !now[vm] {
				nodes = append(nodes, kube.Node{Name: name, VM: vm, ControlPlane: true})
			}
		}
		for vm, name := range a.workers {
			nodes = append(nodes, kube.Node{Name: name, VM: vm, KubeletVersion: "v1.37.4", InternalIP: "10.0.0.30", Ready: !a.silent[vm]})
		}
		return err
	})
}

func (a *api) DNSReady(ctx context.Context) (ready bool, err error) {
	return ready, a.call(ctx, func() error { ready = true; return nil })
}

func (a *api) MoveDNS(ctx context.Context, _ []kube.Node) (bool, error) {
	return false, a.call(ctx, func() error { return nil })
}

func (a *api) SetNames(ctx context.Context, domains []string) (changed bool, err error) {
	return changed, a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		changed = !slices.Equal(a.domains, domains)
		a.domains = slices.Clone(domains)
		return nil
	})
}

func (a *api) RevokeToken(ctx context.Context, vm uuid.UUID) error {
	return a.call(ctx, func() error { a.revoked = append(a.revoked, vm); return nil })
}

func (a *api) SetNode(ctx context.Context, node kube.Node, want kube.NodeSettings) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		a.settings[node.VM] = want
		return nil
	})
}

func (a *api) Drain(ctx context.Context, node kube.Node) (left []string, err error) {
	return left, a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		a.drained[node.VM], left = true, a.pods[node.VM]
		return nil
	})
}

func (a *api) RemoveDeadNode(ctx context.Context, name string) (bool, error) {
	a.world.mu.Lock()
	holds := a.holds[name]
	a.asked = append(a.asked, name)
	a.world.mu.Unlock()
	if holds {
		return false, a.call(ctx, func() error { return nil })
	}
	return true, a.DeleteNode(ctx, name)
}

func (a *api) ForgetPods(ctx context.Context, name string) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		delete(a.stale, name)
		return nil
	})
}

func (a *api) DeleteNode(ctx context.Context, name string) error {
	return a.call(ctx, func() error {
		a.world.mu.Lock()
		defer a.world.mu.Unlock()
		maps.DeleteFunc(a.workers, func(_ uuid.UUID, other string) bool { return name == other })
		maps.DeleteFunc(a.masters, func(_ uuid.UUID, other string) bool { return name == other })
		return nil
	})
}

func (a *api) several() bool {
	a.world.mu.Lock()
	defer a.world.mu.Unlock()
	return len(a.members) > 0
}

// serving are the nodes behind the endpoint of a cluster: in service, with kubeadm done.
func (w *world) serving(ctx context.Context, endpoint string) ([]store.Node, error) {
	nodes, err := w.joined(ctx, endpoint)
	return slices.DeleteFunc(nodes, func(n store.Node) bool { return !w.autoscaling.InService(n.VMID) }), err
}

// joined are the control plane nodes of a cluster that run, with kubeadm done.
func (w *world) joined(ctx context.Context, endpoint string) ([]store.Node, error) {
	clusters, err := w.db.Clusters(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(clusters, func(c store.Cluster) bool { return c.Endpoint != nil && *c.Endpoint == endpoint })
	if i < 0 {
		return nil, errors.New("nobody listens at " + endpoint)
	}
	nodes, err := w.db.Nodes(ctx, clusters[i].ID)
	return slices.DeleteFunc(nodes, func(n store.Node) bool {
		return n.NodeGroupID != nil || n.BootstrappedAt == nil || !w.engine.Runs(n.VMID.String())
	}), err
}

func (w *world) api(endpoint string) *api {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.apis[endpoint] == nil {
		w.apis[endpoint] = &api{
			world: w, endpoint: endpoint, workers: map[uuid.UUID]string{}, pods: map[uuid.UUID][]string{},
			drained: map[uuid.UUID]bool{}, holds: map[string]bool{}, silent: map[uuid.UUID]bool{}, masters: map[uuid.UUID]string{}, settings: map[uuid.UUID]kube.NodeSettings{},
		}
	}
	return w.apis[endpoint]
}

func start(t *testing.T) *world {
	t.Helper()
	w := &world{
		db: storetest.New(t), engine: fake.NewEngine(t), ovn: fake.NewOVN(t), logs: &logBuffer{}, apis: map[string]*api{},
		broken: map[uuid.UUID]bool{}, played: map[uuid.UUID]bool{}, os: "rocky-9",
	}
	w.autoscaling = fake.NewAutoscaling(t, w.engine, w.ovn)
	w.network, w.subnet = w.ovn.AddNetwork("nodes", "10.0.0.0/24")
	w.external, _ = w.ovn.AddNetwork("internet", "203.0.113.0/24")
	w.ovn.Change(w.external, map[string]any{"provider:physical_network": "public"})
	w.ovn.AddRouter("router", w.external, w.subnet)
	w.profile = uuid.MustParse(w.engine.AddVnicProfile("nodes", "nodes"))
	w.template = uuid.MustParse(w.engine.AddTemplate("ovks-1.37"))
	if err := w.db.AddVersion(t.Context(), &store.KubernetesVersion{
		Version: "1.37", Status: openapi.KubernetesVersionStatusAvailable, DefaultOS: "rocky-9",
		Images: []store.KubernetesVersionImage{{OS: "rocky-9", Patch: "1.37.4", TemplateID: w.template}},
	}, "admin@internal"); err != nil {
		t.Fatal(err)
	}

	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	web.Transport = mortal{web.Transport, &w.death}
	w.account = engine.New(w.engine.URL, fake.Username, fake.Password, web)
	if w.groups, err = autoscaling.New(w.autoscaling.URL, w.account.Token(), web); err != nil {
		t.Fatal(err)
	}
	w.networks = ovn.New(w.ovn.Keystone(), fake.Username, fake.Password, web)
	authorities, err := pki.Ensure(t.Context(), w.db.Store, w.db.AddCluster(t, "only-for-its-ca").ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.db.Rows.WithContext(t.Context()).Where("name = ?", "only-for-its-ca").Delete(&store.Cluster{}).Error; err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "apache-ca.pem")
	if err := os.WriteFile(ca, []byte("a comment\n"+authorities.CACertificate()), 0o600); err != nil {
		t.Fatal(err)
	}
	// takes the messages of ovirt-autoscaling: the fake sends again what nobody takes
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.messages = append(w.messages, r.URL.Path+" "+r.Header.Get("X-Autoscaling-Event"))
	}))
	t.Cleanup(receiver.Close)
	w.settings = Settings{
		API:         config.API{PublicURL: receiver.URL, PublicCAFile: ca},
		Nodes:       config.Nodes{DrainTimeout: 15 * time.Minute},
		Autoscaling: config.Autoscaling{Profile: w.autoscaling.Profile, NotificationCAFile: "/run/ovirt-autoscaling/ca.pem"},
		Authority:   authorities.CACertificate(),
	}
	return w
}

// controller is a new instance of the service, which knows nothing of the one before.
func (w *world) controller(t *testing.T) *Controller {
	t.Helper()
	logger, err := logging.New(w.logs, "debug")
	if err != nil {
		t.Fatal(err)
	}
	c := New(w.db.Store, w.groups, w.account, w.networks, w.settings, logger)
	c.Connect = func(endpoint string, _ *pki.Bundle) (Kubernetes, error) { return w.api(endpoint), nil }
	c.ALB = w.balancers
	c.settle, c.every, c.soon = 0, 5*time.Millisecond, 5*time.Millisecond
	return c
}

func (w *world) cluster(t *testing.T, name string) uuid.UUID {
	t.Helper()
	row := &store.Cluster{
		Name: name, KubernetesVersion: "1.37", OS: w.os, ControlPlaneReplicas: max(w.masters, 1), ControlPlaneCPU: 2, ControlPlaneMemoryGB: 4,
		ControlPlaneDiskSizeGB: 40, VnicProfileID: w.profile, SubnetID: uuid.MustParse(w.subnet),
		ExternalNetworkID: uuid.MustParse(w.external), PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12",
		SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA one"},
	}
	if err := w.db.Store.AddCluster(t.Context(), row, "admin@internal"); err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func (w *world) row(t *testing.T, id uuid.UUID) *store.Cluster {
	t.Helper()
	row, err := w.db.Cluster(t.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// play is a round of ovirt-autoscaling and of the nodes.
func (w *world) play(ctx context.Context) error {
	w.autoscaling.Pass()
	clusters, err := w.db.Clusters(ctx)
	if err != nil {
		return err
	}
	for _, c := range clusters {
		for vm, name := range w.autoscaling.Waiting("ovks-" + c.ShortID + "-control-plane") {
			w.mu.Lock()
			played := w.played[vm]
			w.played[vm] = true
			if !played && w.breaks > 0 {
				w.breaks--
				w.broken[vm] = true
			}
			broken := w.broken[vm]
			w.mu.Unlock()
			if played {
				continue
			}
			key := []byte(vm.String())
			turn, err := w.db.ClaimNode(ctx, store.NodeClaim{VMID: vm, ClusterID: c.ID, Name: name, LifecycleState: "Pending:Wait", KeyHash: key})
			if errors.Is(err, store.ErrClusterClosed) {
				continue
			}
			if err != nil {
				return err
			}
			// what internal/bootstrap does when the VM with the role is gone
			if turn.InitVM != nil && !w.autoscaling.Exists(*turn.InitVM) {
				if err := w.db.ReleaseInit(ctx, c.ID, *turn.InitVM); err != nil {
					return err
				}
				if turn, err = w.db.ClaimNode(ctx, store.NodeClaim{VMID: vm, ClusterID: c.ID, Name: name, LifecycleState: "Pending:Wait", KeyHash: key}); err != nil {
					return err
				}
			}
			again := func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				delete(w.played, vm)
			}
			if turn.Action == "" && (c.APISeenAt != nil || c.ControlPlaneReplicas > 1) {
				again() // the replacement of the only one has to wait, and several join one after another
				continue
			}
			if turn.Action != openapi.BootstrapActionInit && (c.ControlPlaneReplicas == 1 || turn.Action != openapi.BootstrapActionJoinControlPlane) {
				return errors.New("the first node does not get the init role")
			}
			// and what it does for the data
			if disk := dataDiskID(c.ID, c.DataGeneration); w.engine.Disks()[disk].Status != "" && !w.engine.Attach(vm.String(), disk) {
				again()
				continue
			}
			report := store.NodeReport{VMID: vm, KeyHash: key, State: openapi.NodeReportStateSucceeded, Message: "done"}
			if broken {
				report.State, report.Message = openapi.NodeReportStateFailed, "kubeadm init: no disk space"
			}
			if c.ControlPlaneReplicas > 1 {
				if c.RestoreID != nil && turn.Action == openapi.BootstrapActionInit {
					w.restored(c, vm)
				}
				if err := w.member(c, name, turn.Action); err != nil {
					return err
				}
			}
			if err := w.db.ReportNode(ctx, report); err != nil {
				return err
			}
		}
		if err := w.playWorkers(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// restored gives the cluster the data of a backup: it has the nodes of then, and none of their VMs may run.
func (w *world) restored(c store.Cluster, by uuid.UUID) {
	a := w.api(*c.Endpoint)
	w.mu.Lock()
	defer w.mu.Unlock()
	a.stale = map[string]bool{}
	for vm, name := range a.masters {
		if vm != by {
			a.stale[name] = true
		}
		if vm != by && w.engine.Runs(vm.String()) {
			a.harm = append(a.harm, "the restore beside "+name)
		}
	}
}

// member is what kubeadm does to etcd on a new control plane node, also when it fails afterwards.
func (w *world) member(c store.Cluster, name string, action openapi.BootstrapAction) error {
	a := w.api(*c.Endpoint)
	w.mu.Lock()
	defer w.mu.Unlock()
	if action == openapi.BootstrapActionInit {
		a.members = nil
	} else if len(a.members) == 0 {
		return errors.New("a node joins an etcd that is not there")
	} else if len(a.stale) > 0 {
		return fmt.Errorf("kubeadm asks the etcd of nodes that are gone: %v", a.stale)
	}
	for _, m := range a.members {
		if m.Learner {
			return errors.New("etcd: too many learner members in cluster")
		}
	}
	w.launched++
	a.members = append(a.members, etcd.Member{ID: w.launched, Name: name})
	return nil
}

func (w *world) playWorkers(ctx context.Context, c store.Cluster) error {
	groups, err := w.db.NodeGroups(ctx, c.ID)
	if err != nil || c.Endpoint == nil {
		return err
	}
	api := w.api(*c.Endpoint)
	for _, g := range groups {
		for vm, name := range w.autoscaling.Waiting("ovks-" + c.ShortID + "-ng-" + g.Name) {
			w.mu.Lock()
			skip := w.played[vm] || w.silent
			w.played[vm] = w.played[vm] || !w.silent
			if !skip && w.breaks > 0 {
				w.breaks--
				w.broken[vm] = true
			}
			broken := w.broken[vm]
			w.mu.Unlock()
			if skip {
				continue
			}
			key := []byte(vm.String())
			turn, err := w.db.ClaimNode(ctx, store.NodeClaim{
				VMID: vm, ClusterID: c.ID, NodeGroupID: &g.ID, Name: name, LifecycleState: "Pending:Wait", KeyHash: key,
			})
			if errors.Is(err, store.ErrClusterClosed) {
				continue
			}
			if err == nil && turn.Action == "" && c.Status == openapi.ClusterStatusUPDATING {
				w.mu.Lock()
				delete(w.played, vm)
				w.mu.Unlock()
				continue
			}
			if err != nil || turn.Action != openapi.BootstrapActionJoin {
				return fmt.Errorf("a worker has to %q: %w", turn.Action, err)
			}
			report := store.NodeReport{VMID: vm, KeyHash: key, State: openapi.NodeReportStateSucceeded, Message: "done"}
			if broken {
				report.State, report.Message = openapi.NodeReportStateFailed, "kubeadm join: no disk space"
			} else {
				w.mu.Lock()
				api.workers[vm] = name
				w.mu.Unlock()
			}
			if err := w.db.ReportNode(ctx, report); err != nil {
				return err
			}
		}
	}
	return nil
}

// drive makes passes over a cluster until it has the status; "" is gone. Every pass has a new
// death to die if left is set, and a controller of its own after it.
func (w *world) drive(t *testing.T, id uuid.UUID, want openapi.ClusterStatus) {
	t.Helper()
	c := w.controller(t)
	for range 60 {
		row := w.row(t, id)
		if row == nil && want == "" || row != nil && row.Status == want {
			return
		}
		if row == nil {
			t.Fatalf("the cluster is gone, not %s", want)
		}
		ctx, kill := context.WithCancel(t.Context())
		w.death.mu.Lock()
		w.death.kill = kill
		w.death.mu.Unlock()
		_, err := c.Pass(ctx, id)
		if ctx.Err() != nil {
			c = w.controller(t)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Logf("a pass: %v", err)
		}
		kill()
		if err := w.play(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	row := w.row(t, id)
	steps, _ := w.db.ClusterSteps(t.Context(), id)
	for _, s := range steps[id] {
		t.Logf("%s %s %s", s.Step, s.State, text(s.Message))
	}
	t.Fatalf("the cluster is %v and does not become %q\n%s", row.Status, want, w.logs)
}

func (w *world) remove(t *testing.T, id uuid.UUID) {
	t.Helper()
	if _, err := w.db.DeleteCluster(t.Context(), id, "admin@internal", false); err != nil {
		t.Fatal(err)
	}
}

// objects is what is there of all clusters.
func (w *world) objects() []string {
	all := append(w.autoscaling.Objects(), w.ovn.Objects()...)
	for _, d := range w.engine.Disks() {
		all = append(all, "disk "+d.Name)
	}
	return all
}

// expect compares the objects with the ones a cluster has.
func (w *world) expect(t *testing.T, id uuid.UUID, secured bool) {
	t.Helper()
	got := w.objects()
	prefix := "ovks-" + id.String()[:8]
	want := []string{"launch template " + prefix + "-control-plane", "group " + prefix + "-control-plane", "instance", "floating IP"}
	if w.masters > 1 {
		want = append(want, slices.Repeat([]string{"instance"}, int(w.masters)-1)...)
	} else {
		want = append(want, "disk "+prefix+"-data")
	}
	for _, kind := range []string{"load balancer ", "listener ", "pool ", "health monitor"} {
		want = append(want, strings.TrimSuffix(kind+prefix+"-api", ""))
	}
	if secured {
		want = append(want, "security group "+prefix+"-nodes", "security group "+prefix+"-control-plane")
	}
	if len(got) != len(want) {
		t.Fatalf("%d objects, not %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for _, w := range want {
		w = strings.Replace(w, "health monitor"+prefix+"-api", "health monitor", 1)
		if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, w) }) {
			t.Errorf("no %s:\n%s", w, strings.Join(got, "\n"))
		}
	}
}

func (w *world) empty(t *testing.T) {
	t.Helper()
	if left := w.objects(); len(left) > 0 {
		t.Fatalf("left behind:\n%s", strings.Join(left, "\n"))
	}
}

// The service may die at any call to another service, before or after it is carried out.
func TestKilledAtEveryCall(t *testing.T) {
	const shards = 3 // side by side, each with every third call
	for _, name := range []string{"create", "delete"} {
		for _, after := range []bool{true, false} {
			for shard := range shards {
				t.Run(fmt.Sprintf("%s/%t/%d", name, after, shard), func(t *testing.T) {
					t.Parallel()
					w := start(t)
					w.ovn.Change(w.network, map[string]any{"port_security_enabled": true})
					w.death.after = after
					for n := shard + 1; ; n += shards {
						id := w.cluster(t, "prod")
						// the first instance has tokens of its own to get
						w.engine.ExpireTokens()
						w.ovn.ExpireTokens()
						survived := false
						if name == "create" {
							survived = w.driveMortal(t, id, openapi.ClusterStatusACTIVE, n)
						} else {
							w.drive(t, id, openapi.ClusterStatusACTIVE)
						}
						w.expect(t, id, true)
						w.remove(t, id)
						if name == "delete" {
							survived = w.driveMortal(t, id, "", n)
						} else {
							w.drive(t, id, "")
						}
						w.empty(t)
						if survived {
							if n < 20 {
								t.Errorf("only %d calls", n)
							}
							t.Logf("less than %d calls", n)
							return
						}
					}
				})
			}
		}
	}
}

// driveMortal is drive with a controller that dies at its nth call. It returns true when there were
// not so many.
func (w *world) driveMortal(t *testing.T, id uuid.UUID, want openapi.ClusterStatus, n int) bool {
	t.Helper()
	w.death.mu.Lock()
	w.death.left = n
	w.death.mu.Unlock()
	w.drive(t, id, want)
	w.death.mu.Lock()
	defer w.death.mu.Unlock()
	survived := w.death.left > 0
	w.death.left = 0
	return survived
}

// The CSI driver is gone with the cluster: nobody else deletes the disk it has just asked for.
func TestDeletionTakesUnfinishedVolumes(t *testing.T) {
	t.Parallel()
	w := start(t)
	w.engine.AddStorageDomain("nfs", "nfs", 1<<40, "")
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	v, err := volumes.New(w.db.Store, w.account, []string{"nfs"}).Create(t.Context(), id, &openapi.VolumeCreate{Name: "a"})
	if err != nil || v.Status != openapi.VolumeStatusCreating || len(w.engine.Disks()) != 2 {
		t.Fatalf("%+v, %v", v, err)
	}
	w.remove(t, id)
	w.drive(t, id, "")
	w.empty(t)
	if left := w.engine.Disks(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}
