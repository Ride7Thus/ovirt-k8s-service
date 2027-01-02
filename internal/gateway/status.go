package gateway

import (
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	api "sigs.k8s.io/gateway-api/apis/v1"
)

// Outcome is what has become of a load balancer.
type Outcome struct {
	// Address is where the users reach it, "" while it has none
	Address string
	// Ready: all of its nodes have the last change
	Ready bool
	// Message tells why it is not ready
	Message string
}

func condition[T, R ~string](kind T, problem *Problem, good R, generation int64) metav1.Condition {
	c := metav1.Condition{Type: string(kind), Status: metav1.ConditionTrue, Reason: string(good), ObservedGeneration: generation}
	if problem != nil {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, problem.Reason, problem.Message
	}
	return c
}

// SetStatus writes into a Gateway what its users want to know, and tells whether that is new.
func (b *Balancer) SetStatus(g *api.Gateway, outcome Outcome) bool {
	before := g.Status.DeepCopy()
	var refused, pending *Problem
	working := 0
	for i := range b.Listeners {
		if b.Listeners[i].works() {
			working++
		}
	}
	if working < len(b.Listeners) {
		refused = &Problem{string(api.GatewayReasonListenersNotValid), "Some listeners do not work: see their conditions"}
	}
	accepted := condition(api.GatewayConditionAccepted, refused, api.GatewayReasonAccepted, b.Generation)
	if working > 0 {
		// the others work
		accepted.Status = metav1.ConditionTrue
	}
	if !outcome.Ready {
		pending = &Problem{string(api.GatewayReasonPending), outcome.Message}
	}
	meta.SetStatusCondition(&g.Status.Conditions, accepted)
	meta.SetStatusCondition(&g.Status.Conditions, condition(api.GatewayConditionProgrammed, pending, api.GatewayReasonProgrammed, b.Generation))

	g.Status.Addresses = nil
	if outcome.Address != "" {
		g.Status.Addresses = []api.GatewayStatusAddress{{Type: ptr.To(api.IPAddressType), Value: outcome.Address}}
	}
	listeners := make([]api.ListenerStatus, len(b.Listeners))
	for i := range b.Listeners {
		l := &b.Listeners[i]
		s := api.ListenerStatus{
			Name: api.SectionName(l.Name), AttachedRoutes: l.Routes,
			SupportedKinds: []api.RouteGroupKind{{Group: ptr.To(api.Group(api.GroupName)), Kind: "HTTPRoute"}},
		}
		for _, old := range g.Status.Listeners {
			if old.Name == s.Name {
				s.Conditions = old.Conditions
			}
		}
		programmed := pending
		if !l.works() {
			programmed = &Problem{string(api.ListenerReasonInvalid), ""}
		}
		meta.SetStatusCondition(&s.Conditions, condition(api.ListenerConditionAccepted, l.Refused, api.ListenerReasonAccepted, b.Generation))
		meta.SetStatusCondition(&s.Conditions, condition(api.ListenerConditionResolvedRefs, l.Unresolved, api.ListenerReasonResolvedRefs, b.Generation))
		meta.SetStatusCondition(&s.Conditions, condition(api.ListenerConditionProgrammed, programmed, api.ListenerReasonProgrammed, b.Generation))
		listeners[i] = s
	}
	g.Status.Listeners = listeners
	return !equality.Semantic.DeepEqual(before, &g.Status)
}

// SetRouteStatus writes into an HTTPRoute what has become of it at the Gateways, and tells whether that is new. What other
// controllers say about it stays.
func SetRouteStatus(r *api.HTTPRoute, balancers []Balancer) bool {
	before := r.Status.DeepCopy()
	var parents []api.RouteParentStatus
	for _, old := range r.Status.Parents {
		if old.ControllerName != ControllerName {
			parents = append(parents, old)
		}
	}
	for i := range balancers {
		for _, a := range balancers[i].Attached {
			if a.Name != nameOf(r) {
				continue
			}
			s := api.RouteParentStatus{ParentRef: a.Parent, ControllerName: ControllerName}
			for _, old := range before.Parents {
				if old.ControllerName == ControllerName && equality.Semantic.DeepEqual(old.ParentRef, a.Parent) {
					s.Conditions = append([]metav1.Condition{}, old.Conditions...)
				}
			}
			meta.SetStatusCondition(&s.Conditions, condition(api.RouteConditionAccepted, a.Refused, api.RouteReasonAccepted, a.Generation))
			meta.SetStatusCondition(&s.Conditions, condition(api.RouteConditionResolvedRefs, a.Unresolved, api.RouteReasonResolvedRefs, a.Generation))
			parents = append(parents, s)
		}
	}
	r.Status.Parents = parents
	return !equality.Semantic.DeepEqual(before, &r.Status)
}
