package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// ImageNic is the NIC of the template with the image of the nodes.
	ImageNic = "nic1"

	hookLaunching   = "ovks-launching"
	hookTerminating = "ovks-terminating"
	// launchingTimeout has room for three attempts of kubeadm; then another VM takes the place
	launchingTimeout = 30 * 60
	// terminatingTimeout is extended while a node is drained; it is long for the time this service
	// is down
	terminatingTimeout = 7200

	// severalDelay is how long the requests to a control plane node may take to end before it leaves; the
	// connections that wait for changes, which all components have, would stay for ever
	severalDelay = 15

	targetName = "ovks"
	// WebhookSecret is the name of the secret that signs the messages of ovirt-autoscaling
	WebhookSecret = "webhook"
)

// machines are the VMs of the control plane, or of a node group: what is asked for them.
type machines struct {
	// group is nil for the control plane
	group *store.NodeGroup
	// name of the objects, naming of the VMs
	name, naming string
	step         openapi.ClusterStepName
	// template is the image; uuid.Nil for a control plane that does not have one yet
	template uuid.UUID

	cpu, memory, disk int32
	profile           uuid.UUID
	ovirtCluster      *uuid.UUID
	minimum, desired  int32
	maximum           int32
	policy            autoscaling.InstanceMaintenancePolicy
	// securityGroups are the kinds of the ones the VMs are in, where the network has port security
	securityGroups []string
}

func (p *pass) controlPlane() machines {
	c := p.cluster
	m := machines{
		name: p.name("control-plane"), naming: c.Name + "-cp", step: openapi.ClusterStepNameControlPlaneGroup,
		cpu: c.ControlPlaneCPU, memory: c.ControlPlaneMemoryGB, disk: c.ControlPlaneDiskSizeGB,
		profile: c.VnicProfileID, ovirtCluster: c.OvirtClusterID,
		minimum: c.ControlPlaneReplicas, desired: c.ControlPlaneReplicas, maximum: c.ControlPlaneReplicas,
		policy:         autoscaling.InstanceMaintenancePolicy{MinHealthyPercentage: 100, MaxHealthyPercentage: 120},
		securityGroups: []string{store.ResourceNodesSecurityGroup, store.ResourceControlPlaneSecurityGroup},
	}
	if c.TemplateID != nil {
		m.template = *c.TemplateID
	}
	if c.ControlPlaneReplicas == 1 {
		// the next one waits for the data disk, which the old one has as long as it is there
		m.policy = autoscaling.InstanceMaintenancePolicy{MinHealthyPercentage: 0, MaxHealthyPercentage: 100}
	}
	return m
}

func (m machines) groupID() *uuid.UUID {
	if m.group == nil {
		return nil
	}
	return &m.group.ID
}

func (p *pass) controlPlaneGroup(ctx context.Context) error {
	_, err := p.ensureMachines(ctx, p.controlPlane())
	return err
}

// ensureMachines makes a group with its size and returns its id.
func (p *pass) ensureMachines(ctx context.Context, m machines) (uuid.UUID, error) {
	template, err := p.launchTemplate(ctx, m)
	if err != nil {
		return uuid.Nil, err
	}
	if m.group == nil && p.cluster.ControlPlaneReplicas == 1 {
		if err := p.dataDisk(ctx); err != nil {
			return uuid.Nil, err
		}
	}
	id, err := p.ensure(ctx, object{
		kind: store.ResourceAutoscalingGroup, group: m.groupID(), name: m.name, step: m.step,
		find: func(ctx context.Context) (string, error) {
			groups, err := p.Autoscaling.Groups(ctx)
			for _, g := range groups {
				if g.Name != m.name {
					continue
				}
				if !p.owns(g) {
					return "", &finalError{"There is an autoscaling group " + m.name + " that is not of this cluster"}
				}
				return g.ID.String(), nil
			}
			return "", err
		},
		create: func(ctx context.Context) (string, error) {
			nics, err := p.nics(ctx, m)
			if err != nil {
				return "", err
			}
			var suspended *[]autoscaling.SuspendProcess
			if m.group == nil && p.cluster.ControlPlaneReplicas > 1 {
				suspended = &[]autoscaling.SuspendProcess{{Process: autoscaling.SuspendProcessProcessReplaceUnhealthy, Reason: new(suspendReason)}}
			}
			g, err := p.Autoscaling.CreateGroup(ctx, autoscaling.GroupCreate{
				SuspendedProcesses: suspended,
				Name:               m.name, NamingTemplate: m.naming, LaunchTemplateID: template, LaunchTemplateVersion: new("$Latest"),
				ClusterConfigurationProfileID: p.Settings.Autoscaling.Profile, MaxSize: int(m.maximum), NetworkInterfaces: nics,
				ScalingMode: new(autoscaling.GroupCreateScalingModeManual), HealthCheckType: new(autoscaling.GroupCreateHealthCheckTypeOvirt),
				InstanceMaintenancePolicy:        &m.policy,
				NewInstancesProtectedFromScaleIn: new(m.group == nil), TerminationNoticeSeconds: new(0), Tags: p.tags(m),
				Operator: p.operator(),
			})
			return g.ID.String(), err
		},
	})
	if err != nil {
		return uuid.Nil, err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return uuid.Nil, err
	}
	// the hooks apply to the VMs that start later: the group stays empty until they are there
	err = p.hooks(ctx, group)
	if clients.IsNotFound(err) {
		return uuid.Nil, &finalError{"The autoscaling group " + m.name + " was deleted"}
	}
	if err != nil {
		return uuid.Nil, err
	}
	if m.group == nil {
		if err := p.attach(ctx, group); err != nil {
			return uuid.Nil, err
		}
	}
	return group, p.resize(ctx, group, m)
}

// roomError tells that a group has a smaller size than it should: its VMs are looked after nevertheless.
type roomError struct{ reason string }

func (e *roomError) Error() string { return e.reason }

// resize gives a group its size. The cluster configuration profile may allow fewer VMs: then
// ovirt-autoscaling would lower the size again and again.
func (p *pass) resize(ctx context.Context, group uuid.UUID, m machines) error {
	now, err := p.Autoscaling.Group(ctx, group)
	if clients.IsNotFound(err) {
		return &finalError{"The autoscaling group " + m.name + " was deleted"}
	}
	if err != nil {
		return err
	}
	if m.group != nil {
		if err := p.removeChosen(ctx, &now, m); err != nil {
			return err
		}
	}
	if now.MinSize == int(m.minimum) && now.DesiredCapacity == int(m.desired) && now.MaxSize == int(m.maximum) {
		return nil
	}
	profile, err := p.Autoscaling.ClusterProfile(ctx, p.Settings.Autoscaling.Profile)
	if err != nil {
		return err
	}
	room := profile.Room(m.cpu, m.memory)
	minimum, desired := int(min(m.minimum, room)), int(min(m.desired, room))
	if now.MinSize != minimum || now.DesiredCapacity != desired || now.MaxSize != int(m.maximum) {
		if _, err := p.Autoscaling.UpdateGroup(ctx, group, autoscaling.GroupUpdate{
			MinSize: &minimum, DesiredCapacity: &desired, MaxSize: new(int(m.maximum)),
		}); err != nil {
			return err
		}
	}
	if room >= m.desired {
		return nil
	}
	return &roomError{fmt.Sprintf("The cluster configuration profile of ovirt-autoscaling allows a group %d vCPUs and %d GiB: "+
		"%d VMs of this size, and %d are wanted", profile.CPUMax, profile.RAMMax, room, m.desired)}
}

func (p *pass) tags(m machines) *map[string]string {
	tags := map[string]string{tagCluster: p.cluster.ID.String()}
	if m.group != nil {
		tags[tagNodeGroup] = m.group.ID.String()
	}
	return &tags
}

func (p *pass) owns(g autoscaling.Group) bool {
	return g.Tags != nil && (*g.Tags)[tagCluster] == p.cluster.ID.String()
}

// nics gives the VMs their security groups, or nil in a network without port security.
func (p *pass) nics(ctx context.Context, m machines) (*[]autoscaling.NetworkInterface, error) {
	if p.resource(store.ResourceNodesSecurityGroup) == nil {
		return nil, nil
	}
	groups := []uuid.UUID{}
	for _, kind := range m.securityGroups {
		id, err := p.external(kind)
		if err != nil {
			return nil, err
		}
		group, err := uuid.Parse(id)
		if err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}
	profile, err := p.Engine.VnicProfile(ctx, m.profile.String())
	if err != nil {
		return nil, err
	}
	network, err := uuid.Parse(profile.NetworkID)
	if err != nil {
		return nil, err
	}
	return &[]autoscaling.NetworkInterface{{Nic: ImageNic, NetworkID: network, SecurityGroupIds: &groups}}, nil
}

func (p *pass) launchTemplate(ctx context.Context, m machines) (uuid.UUID, error) {
	marker := p.marker()
	id, err := p.ensure(ctx, object{
		kind: store.ResourceLaunchTemplate, group: m.groupID(), name: m.name, step: m.step,
		find: func(ctx context.Context) (string, error) {
			templates, err := p.Autoscaling.LaunchTemplates(ctx)
			for _, t := range templates {
				if t.Name != m.name {
					continue
				}
				if t.Description == nil || *t.Description != marker {
					return "", &finalError{"There is a launch template " + m.name + " that is not of this cluster"}
				}
				return t.ID.String(), nil
			}
			return "", err
		},
		create: func(ctx context.Context) (string, error) {
			start, err := p.initialization(ctx)
			if err != nil {
				return "", err
			}
			image := m.template
			if m.group == nil {
				if image, err = p.controlPlaneImage(ctx); err != nil {
					return "", err
				}
			}
			t, err := p.Autoscaling.CreateLaunchTemplate(ctx, autoscaling.LaunchTemplateCreate{
				Name: m.name, Description: &marker, Operator: p.operator(), Version: autoscaling.LaunchTemplateData{
					TemplateID: image, ClusterID: m.ovirtCluster,
					CPU: new(int(m.cpu)), MemoryGb: new(int(m.memory)), DiskSizeGb: new(int(m.disk)),
					VnicProfiles: &[]autoscaling.VnicProfileAssignment{{Nic: ImageNic, VnicProfileID: m.profile}},
					// ovks-node does what it would do
					LifecycleHelper: new(false), Initialization: start, Tags: p.tags(m),
				},
			})
			return t.ID.String(), err
		},
	})
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(id)
}

// controlPlaneImage returns the template the catalog has now, and stores its version of Kubernetes.
func (p *pass) controlPlaneImage(ctx context.Context) (uuid.UUID, error) {
	version, err := p.Store.Version(ctx, p.cluster.KubernetesVersion)
	if err != nil {
		return uuid.Nil, err
	}
	image := version.Image(p.cluster.OS)
	if image == nil {
		return uuid.Nil, fmt.Errorf("the image of Kubernetes %s with %s: %w", version.Version, p.cluster.OS, store.ErrNotFound)
	}
	// before the template: the nodes are told the version, and must have its image
	p.cluster.PlatformVersion, p.cluster.TemplateID = &image.Patch, &image.TemplateID
	return image.TemplateID, p.Store.SetClusterFacts(ctx, p.cluster, "platform_version", "template_id")
}

// refresh gives new VMs the settings that have changed; the running ones stay as they are. It
// returns the versions of the launch template with the size and the image asked for, and the last one.
func (p *pass) refresh(ctx context.Context, m machines) (map[int]bool, autoscaling.LaunchTemplateVersion, error) {
	current, latest := map[int]bool{}, autoscaling.LaunchTemplateVersion{}
	if _, err := p.notificationTarget(ctx); err != nil {
		return nil, latest, err
	}
	template, err := p.launchTemplate(ctx, m)
	if err != nil {
		return nil, latest, err
	}
	versions, err := p.Autoscaling.LaunchTemplateVersions(ctx, template)
	if err != nil {
		return nil, latest, err
	}
	want, err := p.initialization(ctx)
	if err != nil {
		return nil, latest, err
	}
	for _, v := range versions {
		if v.VersionNumber > latest.VersionNumber {
			latest = v
		}
		if is(v.CPU, m.cpu) && is(v.MemoryGb, m.memory) && is(v.DiskSizeGb, m.disk) &&
			(m.template == uuid.Nil || v.TemplateID == m.template) {
			current[v.VersionNumber] = true
		}
	}
	if latest.VersionNumber == 0 {
		return nil, latest, fmt.Errorf("the launch template %s has no version", m.name)
	}
	if has := latest.Initialization; current[latest.VersionNumber] && has != nil &&
		text(has.CustomScript) == text(want.CustomScript) && text(has.AuthorizedSSHKeys) == text(want.AuthorizedSSHKeys) {
		return current, latest, nil
	}
	next := autoscaling.LaunchTemplateVersionCreate{
		SourceVersion: &latest.VersionNumber, Initialization: want,
		CPU: new(int(m.cpu)), MemoryGb: new(int(m.memory)), DiskSizeGb: new(int(m.disk)),
	}
	if m.template != uuid.Nil {
		next.TemplateID = &m.template
	}
	created, err := p.Autoscaling.CreateLaunchTemplateVersion(ctx, template, next)
	if err != nil {
		return nil, latest, err
	}
	p.log.WithField("launch template", m.name).Info("new VMs get the changed settings")
	current[created.VersionNumber] = true
	return current, created, nil
}

func is(has *int, want int32) bool { return has != nil && *has == int(want) }

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// initialization is what a VM starts with: where this service is and how to prove who it is. It has
// no secret of the cluster. ovirt-autoscaling fills in what is in {{ }}.
func (p *pass) initialization(ctx context.Context) (*autoscaling.Initialization, error) {
	in, err := p.enter(ctx)
	if err != nil {
		return nil, err
	}
	pointer, err := json.Marshal(map[string]string{ // #nosec G101 -- the token is filled in later
		"server": in.url(), "address": in.address(), "vm_id": "{{ vm_id }}", "vm_name": "{{ vm_name }}", "instance_token": "{{ instance_token }}",
	})
	if err != nil {
		return nil, err
	}
	type file struct {
		Path        string `yaml:"path"`
		Permissions string `yaml:"permissions"`
		Content     string `yaml:"content"`
	}
	config, err := yaml.Marshal(struct {
		// the name of the API is in /etc/hosts
		ManageHosts bool       `yaml:"manage_etc_hosts"`
		Files       []file     `yaml:"write_files"`
		Commands    [][]string `yaml:"runcmd"`
	}{
		Files: []file{
			{"/etc/ovirt-k8s-service/node.json", "0600", string(pointer) + "\n"},
			{"/etc/pki/ovirt-k8s-service/ca.pem", "0644", p.Settings.Authority},
		},
		Commands: [][]string{{"systemctl", "enable", "--now", "ovks-node.service"}},
	})
	if err != nil {
		return nil, err
	}
	script := "#cloud-config\n" + string(config)
	// "" takes the last key away; nil would leave it
	keys := strings.Join(p.cluster.SSHAuthorizedKeys, "\n")
	return &autoscaling.Initialization{CustomScript: &script, AuthorizedSSHKeys: &keys}, nil
}

func (p *pass) hooks(ctx context.Context, group uuid.UUID) error {
	present, err := p.Autoscaling.LifecycleHooks(ctx, group)
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for _, h := range present {
		has[h.Name] = true
	}
	for _, h := range []autoscaling.LifecycleHookCreate{
		{
			Name: hookLaunching, Transition: autoscaling.LifecycleHookCreateTransitionAutoscalingEC2INSTANCELAUNCHING,
			HeartbeatTimeout: new(launchingTimeout), DefaultResult: new(autoscaling.LifecycleHookCreateDefaultResultABANDON),
		},
		{
			Name: hookTerminating, Transition: autoscaling.LifecycleHookCreateTransitionAutoscalingEC2INSTANCETERMINATING,
			HeartbeatTimeout: new(terminatingTimeout), DefaultResult: new(autoscaling.LifecycleHookCreateDefaultResultCONTINUE),
		},
	} {
		if has[h.Name] {
			continue
		}
		target, err := p.notificationTarget(ctx)
		if err != nil {
			return err
		}
		h.NotificationTargetID = &target
		// a conflict: an earlier request without an answer was carried out
		if _, err := p.Autoscaling.CreateLifecycleHook(ctx, group, h); err != nil && !clients.IsConflict(err) {
			return err
		}
	}
	return nil
}

// notificationTarget is where ovirt-autoscaling sends its messages: one for all clusters of a
// database. Its secret cannot be read back; its name tells which one it has.
func (c *Controller) notificationTarget(ctx context.Context) (uuid.UUID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.target != uuid.Nil {
		return c.target, nil
	}
	key, err := c.Store.ServiceSecret(ctx, WebhookSecret)
	if err != nil {
		return uuid.Nil, err
	}
	secret, address := key.Reveal(), c.Settings.API.PublicURL+"/hooks/v1/autoscaling"
	// the secret is of the database: another ovirt-k8s-service at the same ovirt-autoscaling has its
	// own target, and this one keeps it on another host
	sum := sha256.Sum256([]byte(targetName + ":" + secret))
	name := targetName + "-" + hex.EncodeToString(sum[:4])
	targets, err := c.Autoscaling.NotificationTargets(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	operator := managed(clustersPage)
	for _, t := range targets {
		if t.Name == name && manages(t.Operator, operator) && text(t.URL) == address && text(t.CaFile) == c.Settings.Autoscaling.NotificationCAFile {
			c.target = t.ID
			return t.ID, nil
		}
		if t.Name == name {
			t, err := c.Autoscaling.UpdateNotificationTarget(ctx, t.ID, autoscaling.NotificationTargetUpdate{
				URL: &address, Secret: &secret, CaFile: &c.Settings.Autoscaling.NotificationCAFile, VerifyTLS: new(true),
				Operator: operator,
			})
			if err == nil {
				c.target = t.ID
			}
			return t.ID, err
		}
	}
	t, err := c.Autoscaling.CreateNotificationTarget(ctx, autoscaling.NotificationTargetCreate{
		Name: name, Type: "webhook", URL: &address, Secret: &secret, CaFile: &c.Settings.Autoscaling.NotificationCAFile, VerifyTLS: new(true),
		Operator: operator,
	})
	if err == nil {
		c.target = t.ID
	}
	return t.ID, err
}

// attach puts the VMs of the group that are in service behind the load balancer.
func (p *pass) attach(ctx context.Context, group uuid.UUID) error {
	id, err := p.external(store.ResourceLoadBalancer)
	if err != nil {
		return err
	}
	balancer, err := p.OVN.LoadBalancer(ctx, id)
	if err != nil {
		return err
	}
	if len(balancer.Pools) == 0 {
		return &finalError{"The load balancer has no pool any more"}
	}
	pool, err := uuid.Parse(balancer.Pools[0].ID)
	if err != nil {
		return err
	}
	attached, err := p.Autoscaling.LoadBalancers(ctx, group)
	if err != nil {
		return err
	}
	for _, a := range attached {
		if a.PoolID == pool {
			return nil
		}
	}
	delay := severalDelay
	if p.cluster.ControlPlaneReplicas == 1 {
		// new connections would have nowhere to go: the only control plane node leaves without a delay
		delay = 0
	}
	_, err = p.Autoscaling.AttachLoadBalancer(ctx, group, autoscaling.LoadBalancerAttachmentCreate{
		PoolID: pool, ProtocolPort: apiPort, SubnetID: &p.cluster.SubnetID, DeregistrationDelay: &delay,
	})
	if clients.IsConflict(err) {
		return nil
	}
	return err
}
