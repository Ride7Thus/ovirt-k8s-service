package kube

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
)

var gatewayVersion = schema.GroupVersion{Group: gatewayapi.GroupName, Version: gatewayapi.GroupVersion.Version}

var (
	definitions = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	classes     = gatewayVersion.WithResource("gatewayclasses")
	gateways    = gatewayVersion.WithResource("gateways")
	routes      = gatewayVersion.WithResource("httproutes")
)

// servedWithin is how long the API may take to serve new kinds.
const servedWithin = 30 * time.Second

// InstallGateways gives a cluster the kinds of the Gateway API and our class. Kinds that somebody else has installed stay
// as they are: they may be newer, and another controller may need them.
func (c *Cluster) InstallGateways(ctx context.Context) error {
	foreign, err := c.foreignGateways(ctx)
	if err != nil {
		return err
	}
	if !foreign {
		if err := c.Apply(ctx, addons.GatewayAPI); err != nil {
			return err
		}
	}
	err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, servedWithin, true, func(ctx context.Context) (bool, error) {
		for _, kind := range []schema.GroupVersionResource{classes, gateways, routes} {
			if _, err := c.objects.Resource(kind).List(ctx, metav1.ListOptions{Limit: 1}); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("the Gateway API is not served: %w", err)
	}
	if err := c.Apply(ctx, addons.GatewayClass); err != nil {
		return err
	}
	object, err := c.objects.Resource(classes).Get(ctx, gateway.Class, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the class of the gateways: %w", err)
	}
	var class gatewayapi.GatewayClass
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &class); err != nil {
		return fmt.Errorf("the class of the gateways: %w", err)
	}
	if !meta.SetStatusCondition(&class.Status.Conditions, metav1.Condition{
		Type: string(gatewayapi.GatewayClassConditionStatusAccepted), Status: metav1.ConditionTrue,
		Reason: string(gatewayapi.GatewayClassReasonAccepted), ObservedGeneration: class.Generation,
	}) {
		return nil
	}
	return c.setStatus(ctx, classes, &class, &class.ObjectMeta)
}

// foreignGateways tells whether somebody else has installed the Gateway API.
func (c *Cluster) foreignGateways(ctx context.Context) (bool, error) {
	object, err := c.objects.Resource(definitions).Get(ctx, gateways.GroupResource().String(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the Gateway API: %w", err)
	}
	return !slices.ContainsFunc(object.GetManagedFields(), func(f metav1.ManagedFieldsEntry) bool { return f.Manager == "ovirt-k8s-service" }), nil
}

// Gateways reads what decides about the application load balancers of the cluster. Of the secrets it reads those with the
// certificates of our gateways, no others.
func (c *Cluster) Gateways(ctx context.Context) (gateway.Objects, error) {
	o := gateway.Objects{Services: map[gateway.Name]*corev1.Service{}, Secrets: map[gateway.Name]*corev1.Secret{}}
	if err := read(ctx, c, gateways, &o.Gateways); err != nil {
		return o, err
	}
	if err := read(ctx, c, routes, &o.Routes); err != nil {
		return o, err
	}
	services, secrets := gateway.Needs(o.Gateways, o.Routes)
	for _, name := range services {
		s, err := c.api.CoreV1().Services(name.Namespace).Get(ctx, name.Name, metav1.GetOptions{})
		if err == nil {
			o.Services[name] = s
		} else if !apierrors.IsNotFound(err) {
			return o, fmt.Errorf("the service %s: %w", name, err)
		}
	}
	for _, name := range secrets {
		s, err := c.api.CoreV1().Secrets(name.Namespace).Get(ctx, name.Name, metav1.GetOptions{})
		if err == nil {
			o.Secrets[name] = s
		} else if !apierrors.IsNotFound(err) {
			return o, fmt.Errorf("the secret %s: %w", name, err)
		}
	}
	return o, nil
}

func read[T any](ctx context.Context, c *Cluster, kind schema.GroupVersionResource, into *[]T) error {
	list, err := c.objects.Resource(kind).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("the %s: %w", kind.Resource, err)
	}
	for _, item := range list.Items {
		var value T
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &value); err != nil {
			return fmt.Errorf("the %s: %s: %w", kind.Resource, item.GetName(), err)
		}
		*into = append(*into, value)
	}
	return nil
}

// SetGatewayStatus stores the status of a Gateway.
func (c *Cluster) SetGatewayStatus(ctx context.Context, g *gatewayapi.Gateway) error {
	return c.setStatus(ctx, gateways, g, &g.ObjectMeta)
}

// SetRouteStatus stores the status of an HTTPRoute.
func (c *Cluster) SetRouteStatus(ctx context.Context, r *gatewayapi.HTTPRoute) error {
	return c.setStatus(ctx, routes, r, &r.ObjectMeta)
}

func (c *Cluster) setStatus(ctx context.Context, kind schema.GroupVersionResource, object any, of *metav1.ObjectMeta) error {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
	if err != nil {
		return err
	}
	// its resourceVersion is in it: somebody else's change is not undone
	_, err = c.objects.Resource(kind).Namespace(of.Namespace).UpdateStatus(ctx, &unstructured.Unstructured{Object: content}, metav1.UpdateOptions{FieldManager: "ovirt-k8s-service"})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the status of %s: %w", of.Name, err)
	}
	return nil
}
