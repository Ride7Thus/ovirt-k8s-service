package kube_test

import (
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
)

func TestKubernetesGateways(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	cluster, err := kube.Connect(c.Server, c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	root := func(args ...string) string {
		t.Helper()
		output, err := c.Root(t, args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, output)
		}
		return output
	}
	for range 2 {
		if err := cluster.InstallGateways(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := root("get", "gatewayclass", gateway.Class, "-o", "jsonpath={.status.conditions[?(@.type=='Accepted')].status}"); got != "True" {
		t.Errorf("the class is not accepted: %q", got)
	}
	root("create", "-f", c.Write(t, "objects.yaml", `
apiVersion: v1
kind: Namespace
metadata: {name: shop}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: shop}
spec: {type: NodePort, selector: {app: web}, ports: [{port: 80}]}
---
apiVersion: v1
kind: Secret
metadata: {name: shop-tls, namespace: shop}
stringData: {tls.crt: nothing, tls.key: nothing}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: edge, namespace: shop}
spec:
  gatewayClassName: ovirt-alb
  listeners:
  - {name: http, protocol: HTTP, port: 80}
  - {name: https, protocol: HTTPS, port: 443, tls: {certificateRefs: [{name: shop-tls}]}}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: site, namespace: shop}
spec:
  parentRefs: [{name: edge}]
  rules: [{backendRefs: [{name: web, port: 80}, {name: nothing, port: 80}]}]
`))
	look := func() (gateway.Objects, gateway.Balancer) {
		t.Helper()
		objects, err := cluster.Gateways(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		all := gateway.Translate(objects)
		if len(all) != 1 || len(objects.Services) != 1 || len(objects.Secrets) != 1 {
			t.Fatalf("%d load balancers of %+v", len(all), objects)
		}
		return objects, all[0]
	}
	objects, b := look()
	if p := b.Pools["shop/web:80"]; p.NodePort < 30000 {
		t.Errorf("the node port is %d", p.NodePort)
	}
	// every field of the status has to be one the real API takes
	g, r := &objects.Gateways[0], &objects.Routes[0]
	if !b.SetStatus(g, gateway.Outcome{Address: "203.0.113.9", Ready: true}) || !gateway.SetRouteStatus(r, []gateway.Balancer{b}) {
		t.Fatal("the status is not new")
	}
	if err := cluster.SetGatewayStatus(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	if err := cluster.SetRouteStatus(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if got := root("get", "gateway", "edge", "-n", "shop"); !strings.Contains(got, "203.0.113.9") || !strings.Contains(got, "True") {
		t.Error(got)
	}
	if got := root("get", "httproute", "site", "-n", "shop", "-o", "jsonpath={.status.parents[0].conditions[*].reason}"); got != "Accepted BackendNotFound" {
		t.Error(got)
	}
	objects, b = look()
	if b.SetStatus(&objects.Gateways[0], gateway.Outcome{Address: "203.0.113.9", Ready: true}) || gateway.SetRouteStatus(&objects.Routes[0], []gateway.Balancer{b}) {
		t.Error("what was stored is new again")
	}
}
