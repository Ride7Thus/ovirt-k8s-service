package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
)

func parse[T any](t *testing.T, text string) T {
	t.Helper()
	var value T
	if err := yaml.UnmarshalStrict([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func certificateFor(t *testing.T, host string) *corev1.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{Data: map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}),
	}}
}

func inShop(name string) gateway.Name { return gateway.Name{Namespace: "shop", Name: name} }

// withGateway gives the cluster a shop that is reached by HTTPS.
func (f *farm) withGateway(t *testing.T) {
	t.Helper()
	service := parse[corev1.Service](t, "{metadata: {namespace: shop, name: web}, spec: {type: NodePort, ports: [{port: 80, nodePort: 30080}]}}")
	secret := certificateFor(t, "shop.example.com")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.api.gateways = gateway.Objects{
		Gateways: []gatewayapi.Gateway{parse[gatewayapi.Gateway](t, `
metadata: {namespace: shop, name: edge, uid: edge-uid}
spec:
  gatewayClassName: ovirt-alb
  listeners:
  - {name: http, protocol: HTTP, port: 80}
  - {name: https, protocol: HTTPS, port: 443, tls: {certificateRefs: [{name: shop-tls}]}}
`)},
		Routes: []gatewayapi.HTTPRoute{parse[gatewayapi.HTTPRoute](t, `
metadata: {namespace: shop, name: redirect}
spec:
  parentRefs: [{name: edge, sectionName: http}]
  rules: [{filters: [{type: RequestRedirect, requestRedirect: {scheme: https}}]}]
`), parse[gatewayapi.HTTPRoute](t, `
metadata: {namespace: shop, name: site}
spec:
  hostnames: [shop.example.com]
  parentRefs: [{name: edge, sectionName: https}]
  rules: [{backendRefs: [{name: web, port: 80}]}]
`)},
		Services: map[gateway.Name]*corev1.Service{inShop("web"): &service}, Secrets: map[gateway.Name]*corev1.Secret{inShop("shop-tls"): secret},
	}
}

// change changes the objects in the cluster.
func (f *farm) edit(change func(*gateway.Objects)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.api.gateways)
}

func (f *farm) shown(t *testing.T) []openapi.LoadBalancer {
	t.Helper()
	items, err := f.db.LoadBalancers(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func startBalanced(t *testing.T) (*farm, *fake.ALB) {
	t.Helper()
	w := start(t)
	service := fake.NewALB(t, w.ovn)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	web.Transport = mortal{web.Transport, &w.death}
	w.balancers = alb.New(service.URL, w.account.Token(), web)
	return newFarm(t, w), service
}

func has(lines []string, want ...string) bool {
	return !slices.ContainsFunc(want, func(w string) bool {
		return !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, w) })
	})
}

func TestGateway(t *testing.T) {
	t.Parallel()
	f, service := startBalanced(t)
	f.quiet(t, f.id)
	if got := service.Changes(); len(got) != 0 {
		t.Errorf("changes without a Gateway: %v", got)
	}
	before := f.objects()
	f.withGateway(t)
	f.until(t, "the Gateway is served", func() bool {
		items := f.shown(t)
		return len(items) == 1 && items[0].Status == openapi.LoadBalancerStatusACTIVE
	})
	if got := service.Objects(); !has(got, "load balancer ovks-"+f.short+"-shop-edge", "listener HTTP:80 certificates 0", "listener TERMINATED_HTTPS:443 certificates 1",
		"pool shop/web:80 10.0.0.20:30080", `"hostnames":["shop.example.com"]`, `"scheme":"https"`, "certificate ovks-"+f.short+"-shop-shop-tls") {
		t.Errorf("there is\n%s", strings.Join(got, "\n"))
	}
	item := f.shown(t)[0]
	if item.ID == nil || item.Address == nil || !strings.HasPrefix(*item.Address, "203.0.113.") || item.StatusReason != nil ||
		len(item.Rules) != 2 || item.Rules[0].Route != "shop/site" || item.Rules[1].Redirect == nil || *item.Rules[1].Redirect != "https://{host}{path}" ||
		len(item.Services) != 1 || len(item.Services[0].Nodes) != 1 || !item.Services[0].Nodes[0].Healthy || len(item.Listeners[1].Certificates) != 1 {
		t.Errorf("the users see %+v", item)
	}
	f.edit(func(o *gateway.Objects) {
		g, r := o.Gateways[0], o.Routes[1]
		if !meta.IsStatusConditionTrue(g.Status.Conditions, "Programmed") || len(g.Status.Addresses) != 1 || g.Status.Addresses[0].Value != *item.Address {
			t.Errorf("the Gateway has %+v", g.Status)
		}
		if len(r.Status.Parents) != 1 || !meta.IsStatusConditionTrue(r.Status.Parents[0].Conditions, "Accepted") {
			t.Errorf("the route has %+v", r.Status)
		}
	})
	service.Forget()
	f.round(t)
	if got := service.Changes(); len(got) != 0 {
		t.Errorf("a pass without news changes %v", got)
	}

	// nobody else may change them; what the administrator has released is taken over by the next start
	page := "Kubernetes /ovirt-k8s-service-ui/#/clusters/" + f.id.String()
	if got := service.Operators(); !slices.Equal(got, []string{page, page}) {
		t.Errorf("managed by %q", got)
	}
	service.Release()
	f.round(t)
	if got := service.Operators(); !slices.Equal(got, []string{"", ""}) {
		t.Errorf("released, and managed by %q", got)
	}
	f.c.begin()
	f.round(t)
	if got := service.Operators(); !slices.Equal(got, []string{page, page}) {
		t.Errorf("after a start managed by %q", got)
	}

	// workers take the place of the control plane
	group := f.add(t, "web", 2)
	f.active(t, group.ID)
	f.until(t, "the workers are members", func() bool { return has(service.Objects(), "pool shop/web:80 10.0.0.30:30080 10.0.0.30:30080") })

	// a new certificate takes the place of the old one
	service.Forget()
	f.edit(func(o *gateway.Objects) { o.Secrets[inShop("shop-tls")] = certificateFor(t, "shop.example.com") })
	f.round(t)
	if got := service.Changes(); !slices.Equal(got, []string{"replaceCertificate"}) {
		t.Errorf("a new certificate: %v", got)
	}

	// a renewal the service refuses: the old one stays, and the users see why
	f.edit(func(o *gateway.Objects) { o.Secrets[inShop("shop-tls")] = certificateFor(t, "shop.example.com") })
	service.Fail("replaceCertificate", fake.Status(http.StatusBadRequest))
	f.round(t)
	if item := f.shown(t)[0]; item.Status != openapi.LoadBalancerStatusACTIVE || item.Listeners[1].Problem == nil || !has(service.Objects(), "HTTPS:443 certificates 1") {
		t.Errorf("a refused renewal: %+v\n%s", item, strings.Join(service.Objects(), "\n"))
	}
	f.round(t)
	if item := f.shown(t)[0]; item.Listeners[1].Problem != nil {
		t.Errorf("a renewal at last: %+v", item)
	}

	// a new one it refuses: the port has nothing to show, the others are served
	f.edit(func(o *gateway.Objects) {
		o.Secrets[inShop("other-tls")] = certificateFor(t, "other.example.com")
		o.Gateways[0].Spec.Listeners = append(o.Gateways[0].Spec.Listeners, parse[gatewayapi.Listener](t,
			"{name: other, protocol: HTTPS, port: 8443, tls: {certificateRefs: [{name: other-tls}]}}"))
	})
	service.Fail("createCertificate", fake.Status(http.StatusBadRequest))
	f.round(t)
	if item := f.shown(t)[0]; item.Status != openapi.LoadBalancerStatusACTIVE || item.Listeners[1].Problem != nil || item.Listeners[2].Problem == nil ||
		has(service.Objects(), ":8443") || !has(service.Objects(), "HTTPS:443 certificates 1") {
		t.Errorf("a refused certificate: %+v\n%s", item, strings.Join(service.Objects(), "\n"))
	}
	f.round(t)
	if item := f.shown(t)[0]; item.Listeners[2].Problem != nil || !has(service.Objects(), "HTTPS:8443 certificates 1") {
		t.Errorf("a certificate at last: %+v", item)
	}

	// what the nodes of the load balancer do not have yet, and who is ill
	service.Delay(true)
	f.round(t)
	if item := f.shown(t)[0]; item.Status != openapi.LoadBalancerStatusPENDING || item.StatusReason == nil {
		t.Errorf("late: %+v", item)
	}
	service.Delay(false)
	service.Fail("getRoutes", fake.Status(http.StatusInternalServerError))
	f.round(t)
	if item := f.shown(t)[0]; item.Status != openapi.LoadBalancerStatusFAILED || item.StatusReason == nil || item.Address == nil {
		t.Errorf("failed: %+v", item)
	}

	// only some may connect; a list nobody can read changes nothing and opens no port
	allow := func(list string, more ...gatewayapi.Listener) openapi.LoadBalancer {
		f.edit(func(o *gateway.Objects) {
			o.Gateways[0].Annotations = map[string]string{gateway.AllowedCIDRs: list}
			o.Gateways[0].Spec.Listeners = append(o.Gateways[0].Spec.Listeners, more...)
		})
		f.round(t)
		return f.shown(t)[0]
	}
	if item := allow("198.51.100.0/24"); item.Status != openapi.LoadBalancerStatusACTIVE || item.AllowedCidrs == nil || !slices.Equal(*item.AllowedCidrs, []string{"198.51.100.0/24"}) ||
		!has(service.Objects(), "HTTP:80 certificates 0 for [198.51.100.0/24]", "HTTPS:443 certificates 1 for [198.51.100.0/24]") {
		t.Errorf("some may connect: %+v\n%s", item, strings.Join(service.Objects(), "\n"))
	}
	if item := allow("the office", parse[gatewayapi.Listener](t, "{name: late, protocol: HTTP, port: 8080}")); item.Status != openapi.LoadBalancerStatusFAILED ||
		item.AllowedCidrs != nil || item.StatusReason == nil || !strings.Contains(*item.StatusReason, "the office") || has(service.Objects(), ":8080") ||
		!has(service.Objects(), "HTTP:80 certificates 0 for [198.51.100.0/24]") {
		t.Errorf("an unreadable list: %+v\n%s", item, strings.Join(service.Objects(), "\n"))
	}
	if item := allow("198.51.100.0/24"); item.Status != openapi.LoadBalancerStatusACTIVE || !has(service.Objects(), "HTTP:8080 certificates 0 for [198.51.100.0/24]") {
		t.Errorf("a readable list: %+v\n%s", item, strings.Join(service.Objects(), "\n"))
	}

	// internal, and only HTTP
	f.edit(func(o *gateway.Objects) {
		o.Gateways[0].Annotations = map[string]string{gateway.Internal: "true"}
		o.Gateways[0].Spec.Listeners = o.Gateways[0].Spec.Listeners[:1]
	})
	f.round(t)
	if item := f.shown(t)[0]; item.Address == nil || !strings.HasPrefix(*item.Address, "10.0.0.") || item.Routes[1].Problem == nil {
		t.Errorf("internal: %+v", item)
	}
	if got := service.Objects(); has(got, ":443") || has(got, "pool ") || has(got, "certificate ") {
		t.Errorf("left is\n%s", strings.Join(got, "\n"))
	}

	f.edit(func(o *gateway.Objects) { *o = gateway.Objects{} })
	f.round(t)
	if got := service.Objects(); len(got) != 0 || len(f.shown(t)) != 0 {
		t.Errorf("without the Gateway there is %v, shown is %+v", got, f.shown(t))
	}
	f.deleteGroup(t, group.ID, true)
	f.gone(t, group.ID)
	if after := f.objects(); len(after) != len(before) {
		t.Errorf("left is\n%s", strings.Join(after, "\n"))
	}
}

// The service may die at any call while it makes a load balancer or deletes the cluster with it.
func TestGatewayKilledAtEveryCall(t *testing.T) {
	t.Parallel()
	f, service := startBalanced(t)
	f.withGateway(t)
	for n := 1; ; n++ {
		if n > 200 {
			t.Fatal("no end")
		}
		f.edit(func(o *gateway.Objects) { o.Gateways[0].UID = types.UID(uuid.NewString()) })
		f.death.mu.Lock()
		f.death.left, f.death.after = n, n%2 == 0
		f.death.mu.Unlock()
		f.round(t)
		f.death.mu.Lock()
		survived := f.death.left > 0
		f.death.left = 0
		f.death.mu.Unlock()
		f.round(t)
		f.round(t)
		var balancers int
		for _, line := range service.Objects() {
			if strings.HasPrefix(line, "load balancer") {
				balancers++
			}
		}
		if item := f.shown(t); balancers != 1 || len(item) != 1 || item[0].Status != openapi.LoadBalancerStatusACTIVE {
			t.Fatalf("call %d: %d load balancers\n%s\n%+v", n, balancers, strings.Join(service.Objects(), "\n"), item)
		}
		if survived {
			break
		}
	}
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
	if got := service.Objects(); len(got) != 0 {
		t.Errorf("left is\n%s", strings.Join(got, "\n"))
	}
}
