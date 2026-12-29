package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

// delete takes away what the cluster has in the other services, and then the cluster. It looks for
// the objects themselves: they may be there without a trace in the database, or not be there any
// more. What others depend on goes last, once the others are gone.
func (p *pass) delete(ctx context.Context) (time.Duration, error) {
	for _, remove := range []func(context.Context) (string, error){
		// a volume may be attached to a VM until the VMs are gone
		p.deleteGroups, p.deleteDataDisk, p.deleteVolumes, p.deleteLaunchTemplates,
		// before the load balancer, which would only cut it off: nobody could tell whose it is, but
		// for its description
		p.deleteFloatingIPs, p.deleteLoadBalancers, p.deleteSecurityGroups,
	} {
		left, err := remove(ctx)
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		if err != nil {
			return 0, p.blocked(ctx, "Waiting for: "+describe(err), err)
		}
		if left != "" {
			return p.soon, p.blocked(ctx, "Being deleted: "+left, nil)
		}
	}
	if kind := p.unsettled(p.resources); kind != "" {
		return p.soon, p.blocked(ctx, "It is not known yet whether the last request to create the "+kind+" was carried out", nil)
	}
	p.log.Info("the cluster is deleted")
	return 0, p.Store.RemoveCluster(ctx, p.cluster.ID)
}

// unsettled returns the kind of an object that may still appear, "" when there is none.
func (p *pass) unsettled(resources []store.Resource) string {
	for _, r := range resources {
		if r.ExternalID == nil && r.TriedAt != nil && p.now().Sub(*r.TriedAt) < p.settle {
			return spoken(r.Kind)
		}
	}
	return ""
}

// blocked tells the users what the deletion waits for, and returns the cause.
func (p *pass) blocked(ctx context.Context, reason string, cause error) error {
	if text(p.cluster.StatusReason) != reason {
		p.cluster.StatusReason = &reason
		if err := p.Store.SetClusterFacts(ctx, p.cluster, "status_reason"); err != nil {
			return err
		}
	}
	return cause
}

// known tells whether the database has the id of an object, of the cluster or of its node groups.
func (p *pass) known(kind, id string) bool {
	return slices.ContainsFunc(p.resources, func(r store.Resource) bool {
		return r.Kind == kind && r.ExternalID != nil && *r.ExternalID == id
	})
}

// deleteGroups is done when the VMs are gone too.
func (p *pass) deleteGroups(ctx context.Context) (string, error) {
	groups, err := p.Autoscaling.Groups(ctx)
	if err != nil {
		return "", err
	}
	left := ""
	for _, g := range groups {
		if !p.owns(g) && !p.known(store.ResourceAutoscalingGroup, g.ID.String()) {
			continue
		}
		left = "the VMs of " + g.Name
		if g.MarkedForDeletion != nil && *g.MarkedForDeletion {
			continue
		}
		if err := p.Autoscaling.DeleteGroup(ctx, g.ID); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return left, nil
}

// volumes makes no new ones, so it needs no storage domains.
func (p *pass) volumes() *volumes.Service { return volumes.New(p.Store, p.Engine, nil) }

func (p *pass) deleteVolumes(ctx context.Context) (string, error) {
	left, err := p.volumes().Clean(ctx, p.cluster.ID)
	var conflict *volumes.ConflictError
	if errors.As(err, &conflict) {
		return "", waitFor("%v", err)
	}
	return left, err
}

func (p *pass) deleteLaunchTemplates(ctx context.Context) (string, error) {
	templates, err := p.Autoscaling.LaunchTemplates(ctx)
	if err != nil {
		return "", err
	}
	left := ""
	for _, t := range templates {
		if text(t.Description) != p.marker() && !p.known(store.ResourceLaunchTemplate, t.ID.String()) {
			continue
		}
		left = "the launch template " + t.Name
		if err := p.Autoscaling.DeleteLaunchTemplate(ctx, t.ID); notFoundIsFine(err) != nil && !clients.IsConflict(err) {
			return "", err
		}
	}
	return left, nil
}

func (p *pass) deleteFloatingIPs(ctx context.Context) (string, error) {
	addresses, err := p.OVN.FloatingIPs(ctx, nil)
	if err != nil {
		return "", err
	}
	left := ""
	for _, f := range addresses {
		if f.Description != p.marker() && !p.known(store.ResourceFloatingIP, f.ID) {
			continue
		}
		left = "the floating IP " + f.Address
		if err := p.OVN.DeleteFloatingIP(ctx, f.ID); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return left, nil
}

func (p *pass) deleteLoadBalancers(ctx context.Context) (string, error) {
	balancers, err := p.OVN.LoadBalancers(ctx, nil)
	if err != nil {
		return "", err
	}
	left := ""
	for _, b := range balancers {
		if !slices.Contains(b.Tags, p.marker()) && !p.known(store.ResourceLoadBalancer, b.ID) {
			continue
		}
		left = "the load balancer " + b.Name
		if err := p.OVN.DeleteLoadBalancer(ctx, b.ID); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return left, nil
}

func (p *pass) deleteSecurityGroups(ctx context.Context) (string, error) {
	groups, err := p.OVN.SecurityGroups(ctx, nil)
	if err != nil {
		return "", err
	}
	left := ""
	for _, g := range groups {
		if g.Description != p.marker() && !p.known(store.ResourceNodesSecurityGroup, g.ID) && !p.known(store.ResourceControlPlaneSecurityGroup, g.ID) {
			continue
		}
		left = "the security group " + g.Name
		if err := p.OVN.DeleteSecurityGroup(ctx, g.ID); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return left, nil
}
