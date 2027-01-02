package controller

import (
	"context"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
)

// Where the UI of this service is, on the host of the engine and in WebAdmin: its plugin has the same ones.
const (
	clustersPage  = "/ovirt-k8s-service-ui/#/clusters"
	webadminPlace = "kubernetes"
)

// managed tells ovirt-autoscaling that an object is of this service: nobody else may change it there, and its UI
// leads to page.
func managed(page string) *autoscaling.OperatorInput {
	return &autoscaling.OperatorInput{Name: "Kubernetes", URL: &page, WebadminPlace: new(webadminPlace)}
}

func (p *pass) operator() *autoscaling.OperatorInput {
	return managed(clustersPage + "/" + p.cluster.ID.String())
}

func manages(is *autoscaling.Operator, want *autoscaling.OperatorInput) bool {
	return is != nil && is.Name == want.Name && text(is.URL) == text(want.URL) && text(is.WebadminPlace) == text(want.WebadminPlace)
}

// takeOver marks the groups and launch templates of the cluster that are not marked yet, once after this instance became
// the active one: an older version made them, or the administrator of ovirt-autoscaling has released them.
func (p *pass) takeOver(ctx context.Context) error {
	p.mu.Lock()
	done := p.taken[p.cluster.ID]
	p.mu.Unlock()
	if done {
		return nil
	}
	want := p.operator()
	groups, err := p.Autoscaling.Groups(ctx)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if !p.owns(g) || g.MarkedForDeletion != nil && *g.MarkedForDeletion || manages(g.Operator, want) {
			continue
		}
		if _, err := p.Autoscaling.UpdateGroup(ctx, g.ID, autoscaling.GroupUpdate{Operator: want}); notFoundIsFine(err) != nil {
			return err
		}
		p.log.WithField("group", g.Name).Info("the autoscaling group is managed by this service")
	}
	templates, err := p.Autoscaling.LaunchTemplates(ctx)
	if err != nil {
		return err
	}
	for _, t := range templates {
		if text(t.Description) != p.marker() || manages(t.Operator, want) {
			continue
		}
		if _, err := p.Autoscaling.UpdateLaunchTemplate(ctx, t.ID, autoscaling.LaunchTemplateUpdate{Operator: want}); notFoundIsFine(err) != nil {
			return err
		}
		p.log.WithField("template", t.Name).Info("the launch template is managed by this service")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.taken[p.cluster.ID] = true
	return nil
}
