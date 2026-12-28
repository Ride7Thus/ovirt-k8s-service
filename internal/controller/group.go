package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// nic is the one of the image
	nic = "nic1"

	hookLaunching   = "ovks-launching"
	hookTerminating = "ovks-terminating"
	// launchingTimeout has room for three attempts of kubeadm; then another VM takes the place
	launchingTimeout = 30 * 60
	// terminatingTimeout is extended while a node is drained; it is long for the time this service
	// is down
	terminatingTimeout = 7200

	targetName = "ovks"
	// WebhookSecret is the name of the secret that signs the messages of ovirt-autoscaling
	WebhookSecret = "webhook"
)

func (p *pass) controlPlaneGroup(ctx context.Context) error {
	template, err := p.launchTemplate(ctx)
	if err != nil {
		return err
	}
	name := p.name("control-plane")
	id, err := p.ensure(ctx, object{
		kind: store.ResourceAutoscalingGroup, name: name, step: openapi.ClusterStepNameControlPlaneGroup,
		find: func(ctx context.Context) (string, error) {
			groups, err := p.Autoscaling.Groups(ctx)
			for _, g := range groups {
				if g.Name != name {
					continue
				}
				if !p.owns(g) {
					return "", &finalError{"There is an autoscaling group " + name + " that is not of this cluster"}
				}
				return g.ID.String(), nil
			}
			return "", err
		},
		create: func(ctx context.Context) (string, error) {
			nics, err := p.nics(ctx)
			if err != nil {
				return "", err
			}
			g, err := p.Autoscaling.CreateGroup(ctx, autoscaling.GroupCreate{
				Name: name, NamingTemplate: p.cluster.Name + "-cp", LaunchTemplateID: template, LaunchTemplateVersion: new("$Latest"),
				ClusterConfigurationProfileID: p.Settings.Autoscaling.Profile, MaxSize: int(p.cluster.ControlPlaneReplicas), NetworkInterfaces: nics,
				ScalingMode: new(autoscaling.GroupCreateScalingModeManual), HealthCheckType: new(autoscaling.GroupCreateHealthCheckTypeOvirt),
				InstanceMaintenancePolicy:        &autoscaling.InstanceMaintenancePolicy{MinHealthyPercentage: 100, MaxHealthyPercentage: 120},
				NewInstancesProtectedFromScaleIn: new(true), TerminationNoticeSeconds: new(0), Tags: p.tags(),
			})
			return g.ID.String(), err
		},
	})
	if err != nil {
		return err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	// the hooks apply to the VMs that start later: the group stays empty until they are there
	if err := p.hooks(ctx, group); err != nil {
		return err
	}
	if err := p.attach(ctx, group); err != nil {
		return err
	}
	now, err := p.Autoscaling.Group(ctx, group)
	if err != nil {
		return err
	}
	size := int(p.cluster.ControlPlaneReplicas)
	if now.MinSize == size && now.DesiredCapacity == size {
		return nil
	}
	_, err = p.Autoscaling.UpdateGroup(ctx, group, autoscaling.GroupUpdate{MinSize: &size, DesiredCapacity: &size})
	return err
}

func (p *pass) tags() *map[string]string {
	return &map[string]string{tagCluster: p.cluster.ID.String()}
}

func (p *pass) owns(g autoscaling.Group) bool {
	return g.Tags != nil && (*g.Tags)[tagCluster] == p.cluster.ID.String()
}

// nics gives the VMs their security groups, or nil in a network without port security.
func (p *pass) nics(ctx context.Context) (*[]autoscaling.NetworkInterface, error) {
	if p.resource(store.ResourceNodesSecurityGroup) == nil {
		return nil, nil
	}
	groups := []uuid.UUID{}
	for _, kind := range []string{store.ResourceNodesSecurityGroup, store.ResourceControlPlaneSecurityGroup} {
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
	profile, err := p.Engine.VnicProfile(ctx, p.cluster.VnicProfileID.String())
	if err != nil {
		return nil, err
	}
	network, err := uuid.Parse(profile.NetworkID)
	if err != nil {
		return nil, err
	}
	return &[]autoscaling.NetworkInterface{{Nic: nic, NetworkID: network, SecurityGroupIds: &groups}}, nil
}

func (p *pass) launchTemplate(ctx context.Context) (uuid.UUID, error) {
	name, marker := p.name("control-plane"), p.marker()
	id, err := p.ensure(ctx, object{
		kind: store.ResourceLaunchTemplate, name: name, step: openapi.ClusterStepNameControlPlaneGroup,
		find: func(ctx context.Context) (string, error) {
			templates, err := p.Autoscaling.LaunchTemplates(ctx)
			for _, t := range templates {
				if t.Name != name {
					continue
				}
				if t.Description == nil || *t.Description != marker {
					return "", &finalError{"There is a launch template " + name + " that is not of this cluster"}
				}
				return t.ID.String(), nil
			}
			return "", err
		},
		create: func(ctx context.Context) (string, error) {
			version, err := p.Store.Version(ctx, p.cluster.KubernetesVersion)
			if err != nil {
				return "", err
			}
			start, err := p.initialization()
			if err != nil {
				return "", err
			}
			// before the template: the nodes are told the version, and must have its image
			p.cluster.PlatformVersion = &version.Patch
			if err := p.Store.SetClusterFacts(ctx, p.cluster, "platform_version"); err != nil {
				return "", err
			}
			t, err := p.Autoscaling.CreateLaunchTemplate(ctx, autoscaling.LaunchTemplateCreate{
				Name: name, Description: &marker, Version: autoscaling.LaunchTemplateData{
					TemplateID: version.TemplateID, ClusterID: p.cluster.OvirtClusterID,
					CPU: new(int(p.cluster.ControlPlaneCPU)), MemoryGb: new(int(p.cluster.ControlPlaneMemoryGB)),
					DiskSizeGb:   new(int(p.cluster.ControlPlaneDiskSizeGB)),
					VnicProfiles: &[]autoscaling.VnicProfileAssignment{{Nic: nic, VnicProfileID: p.cluster.VnicProfileID}},
					// ovks-node does what it would do
					LifecycleHelper: new(false), Initialization: start, Tags: p.tags(),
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

// refresh gives new VMs the settings that have changed; the running ones stay as they are.
func (p *pass) refresh(ctx context.Context) error {
	id, err := p.external(store.ResourceLaunchTemplate)
	if err != nil {
		return err
	}
	template, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	versions, err := p.Autoscaling.LaunchTemplateVersions(ctx, template)
	if err != nil {
		return err
	}
	want, err := p.initialization()
	if err != nil {
		return err
	}
	latest := autoscaling.LaunchTemplateVersion{}
	for _, v := range versions {
		if v.VersionNumber > latest.VersionNumber {
			latest = v
		}
	}
	if has := latest.Initialization; latest.VersionNumber == 0 || has != nil &&
		reflect.DeepEqual(has.CustomScript, want.CustomScript) && text(has.AuthorizedSSHKeys) == text(want.AuthorizedSSHKeys) {
		return nil
	}
	_, err = p.Autoscaling.CreateLaunchTemplateVersion(ctx, template, autoscaling.LaunchTemplateVersionCreate{
		SourceVersion: &latest.VersionNumber, Initialization: want,
	})
	if err == nil {
		p.log.Info("new VMs of the control plane get the changed settings")
	}
	return err
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// initialization is what a VM starts with: where this service is and how to prove who it is. It has
// no secret of the cluster. ovirt-autoscaling fills in what is in {{ }}.
func (p *pass) initialization() (*autoscaling.Initialization, error) {
	authorities, err := p.Settings.API.Authorities()
	if err != nil {
		return nil, err
	}
	pointer, err := json.Marshal(map[string]string{ // #nosec G101 -- the token is filled in later
		"server": p.Settings.API.PublicURL, "vm_id": "{{ vm_id }}", "vm_name": "{{ vm_name }}", "instance_token": "{{ instance_token }}",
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
			{"/etc/pki/ovirt-k8s-service/ca.pem", "0644", authorities},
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

// notificationTarget is where ovirt-autoscaling sends its messages: one for all clusters. Its
// secret cannot be read back, so it is set once by each active controller.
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
	targets, err := c.Autoscaling.NotificationTargets(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	for _, t := range targets {
		if t.Name == targetName {
			t, err := c.Autoscaling.UpdateNotificationTarget(ctx, t.ID, autoscaling.NotificationTargetUpdate{
				URL: &address, Secret: &secret, CaFile: &c.Settings.Autoscaling.NotificationCAFile, VerifyTLS: new(true),
			})
			if err == nil {
				c.target = t.ID
			}
			return t.ID, err
		}
	}
	t, err := c.Autoscaling.CreateNotificationTarget(ctx, autoscaling.NotificationTargetCreate{
		Name: targetName, Type: "webhook", URL: &address, Secret: &secret, CaFile: &c.Settings.Autoscaling.NotificationCAFile, VerifyTLS: new(true),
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
	_, err = p.Autoscaling.AttachLoadBalancer(ctx, group, autoscaling.LoadBalancerAttachmentCreate{
		PoolID: pool, ProtocolPort: apiPort, SubnetID: &p.cluster.SubnetID,
	})
	if clients.IsConflict(err) {
		return nil
	}
	return err
}
