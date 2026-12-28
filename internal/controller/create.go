package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

type step struct {
	run func(*pass, context.Context) error
	// timeout ends the creation. It is long where a service may be down for maintenance, or a VM
	// may have to be replaced.
	timeout time.Duration
}

var steps = map[openapi.ClusterStepName]step{
	openapi.ClusterStepNameCertificates:      {(*pass).certificates, 30 * time.Minute},
	openapi.ClusterStepNameSecurityGroups:    {(*pass).securityGroups, 30 * time.Minute},
	openapi.ClusterStepNameLoadBalancer:      {(*pass).loadBalancer, 30 * time.Minute},
	openapi.ClusterStepNameFloatingIP:        {(*pass).floatingIP, 30 * time.Minute},
	openapi.ClusterStepNameControlPlaneGroup: {(*pass).controlPlaneGroup, 30 * time.Minute},
	openapi.ClusterStepNameControlPlaneInit:  {(*pass).controlPlaneInit, 75 * time.Minute},
	openapi.ClusterStepNameAPIAvailable:      {(*pass).apiAvailable, 20 * time.Minute},
	openapi.ClusterStepNameClusterNetwork:    {(*pass).clusterNetwork, 20 * time.Minute},
	openapi.ClusterStepNameControlPlaneJoin:  {(*pass).controlPlaneJoin, 75 * time.Minute},
	openapi.ClusterStepNameReady:             {(*pass).ready, 30 * time.Minute},
}

// create takes the steps that are not done, one after another, as far as it gets.
func (p *pass) create(ctx context.Context) (time.Duration, error) {
	all, err := p.Store.ClusterSteps(ctx, p.cluster.ID)
	if err != nil {
		return 0, err
	}
	for _, s := range all[p.cluster.ID] {
		if s.State == openapi.ClusterStepStateDone || s.State == openapi.ClusterStepStateSkipped {
			continue
		}
		// a user may have deleted the cluster meanwhile
		if p.cluster, err = p.Store.Cluster(ctx, p.cluster.ID); err != nil || p.cluster.Status != openapi.ClusterStatusCREATING {
			return 0, err
		}
		finished, err := p.take(ctx, s)
		if err != nil || !finished {
			return p.soon, err
		}
	}
	reason := "The cluster is ready to use"
	_, err = p.Store.SetClusterStatus(ctx, p.cluster.ID, openapi.ClusterStatusCREATING, openapi.ClusterStatusACTIVE, nil,
		store.Event{Type: openapi.EventTypeNormal, Reason: "ClusterActive", Message: reason})
	p.log.Info("the cluster is active")
	return later, err
}

// take runs a step and stores what came of it. It returns true when the next one can start.
func (p *pass) take(ctx context.Context, s store.ClusterStep) (bool, error) {
	before := s
	now := p.now().UTC()
	if s.StartedAt == nil {
		s.State, s.StartedAt = openapi.ClusterStepStateRunning, &now
		if err := p.Store.SetClusterStep(ctx, s); err != nil {
			return false, err
		}
		before = s
	}
	err := steps[s.Step].run(p, ctx)
	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}
	now = p.now().UTC()
	if err == nil || errors.Is(err, errSkip) {
		s.State, s.FinishedAt, s.Message = openapi.ClusterStepStateDone, &now, nil
		if err != nil {
			s.State = openapi.ClusterStepStateSkipped
		}
		p.log.WithField("step", s.Step).Info("a step is done")
		return true, p.Store.SetClusterStep(ctx, s)
	}

	reason := describe(err)
	since := *s.StartedAt
	if since.Before(p.started) {
		since = p.started
	}
	late := now.Sub(since) > steps[s.Step].timeout
	if isFinal(err) || late {
		if late {
			reason = "It took too long: " + reason
		}
		return false, p.fail(ctx, s, reason, err)
	}
	if before.Message == nil || *before.Message != reason {
		s.Message = &reason
		p.log.WithField("step", s.Step).Info("waiting: " + err.Error())
		if err := p.Store.SetClusterStep(ctx, s); err != nil {
			return false, err
		}
	}
	var wait *waitError
	if errors.As(err, &wait) {
		return false, nil
	}
	return false, err
}

func (p *pass) fail(ctx context.Context, s store.ClusterStep, reason string, cause error) error {
	now := p.now().UTC()
	s.State, s.FinishedAt, s.Message = openapi.ClusterStepStateFailed, &now, &reason
	if err := p.Store.SetClusterStep(ctx, s); err != nil {
		return err
	}
	reason = string(s.Step) + ": " + reason
	p.log.WithError(cause).WithField("step", s.Step).Error("the creation of the cluster has failed")
	_, err := p.Store.SetClusterStatus(ctx, p.cluster.ID, openapi.ClusterStatusCREATING, openapi.ClusterStatusFAILED, &reason,
		store.Event{Type: openapi.EventTypeWarning, Reason: "ClusterFailed", Message: reason})
	return err
}

// resource returns the object of the cluster itself of a kind, or nil.
func (p *pass) resource(kind string) *store.Resource { return p.resourceOf(nil, kind) }

// resourceOf returns the object of a node group of a kind, or nil.
func (p *pass) resourceOf(group *uuid.UUID, kind string) *store.Resource {
	i := slices.IndexFunc(p.resources, func(r store.Resource) bool {
		return r.Kind == kind && (r.NodeGroupID == nil) == (group == nil) && (group == nil || *r.NodeGroupID == *group)
	})
	if i < 0 {
		return nil
	}
	return &p.resources[i]
}

// external returns the id of an object an earlier step has made.
func (p *pass) external(kind string) (string, error) {
	if r := p.resource(kind); r != nil && r.ExternalID != nil {
		return *r.ExternalID, nil
	}
	return "", errors.New("there is no " + kind + " yet")
}

// spoken is a kind for users.
func spoken(kind string) string { return strings.ReplaceAll(kind, "-", " ") }

// object is something to create once.
type object struct {
	kind string
	// group is nil for an object of the cluster itself
	group *uuid.UUID
	name  string
	step  openapi.ClusterStepName
	// find returns the id of the object, "" when it is not there
	find func(context.Context) (string, error)
	// create returns the id of the new object
	create func(context.Context) (string, error)
}

// ensure makes an object and returns its id. A request without an answer may have been carried out,
// or still be: then the object is looked for, for some time, before it is asked for again.
func (p *pass) ensure(ctx context.Context, o object) (string, error) {
	row := p.resourceOf(o.group, o.kind)
	if row == nil {
		stored, err := p.Store.AddResource(ctx, store.Resource{ClusterID: p.cluster.ID, NodeGroupID: o.group, Kind: o.kind, Name: o.name, Step: string(o.step)})
		if err != nil {
			return "", err
		}
		p.resources = append(p.resources, *stored)
		row = &p.resources[len(p.resources)-1]
	}
	if row.ExternalID != nil {
		return *row.ExternalID, nil
	}
	id, err := o.find(ctx)
	if err != nil {
		return "", err
	}
	if id == "" {
		now := p.now().UTC()
		if row.TriedAt != nil && now.Sub(*row.TriedAt) < p.settle {
			return "", waitFor("It is not known yet whether the last request to create the %s was carried out", spoken(o.kind))
		}
		row.TriedAt = &now
		if err := p.Store.SaveResource(ctx, row); err != nil {
			return "", err
		}
		if id, err = o.create(ctx); err != nil {
			if !clients.OutcomeUnknown(err) && ctx.Err() == nil {
				row.TriedAt = nil
				err = errors.Join(err, p.Store.SaveResource(ctx, row))
			}
			return "", err
		}
		p.log.WithField("id", id).Info("created: " + o.kind)
	}
	row.ExternalID, row.TriedAt = &id, nil
	return id, p.Store.SaveResource(ctx, row)
}
