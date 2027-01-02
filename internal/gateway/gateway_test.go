package gateway_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
)

// read makes an object of YAML, as a user writes it.
func read[T any](t *testing.T, text string) T {
	t.Helper()
	var value T
	if err := yaml.UnmarshalStrict([]byte(strings.ReplaceAll(text, "\t", "  ")), &value); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	return value
}

func secretOf(t *testing.T, name string, hosts ...string) *corev1.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: hosts, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Data: map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}),
	}}
}

const edge = `
metadata: {namespace: shop, name: edge, uid: edge-uid, generation: 3}
spec:
  gatewayClassName: ovirt-alb
  listeners:
  - {name: http, protocol: HTTP, port: 80}
  - {name: https, protocol: HTTPS, port: 443, hostname: '*.example.com', tls: {certificateRefs: [{name: wildcard}]}}
  - {name: other, protocol: HTTPS, port: 443, hostname: example.org, tls: {certificateRefs: [{name: org}]}}
`

// objects are a Gateway, two services and the routes.
func objects(t *testing.T, gatewayText string, routes ...string) gateway.Objects {
	t.Helper()
	o := gateway.Objects{
		Gateways: []gatewayapi.Gateway{read[gatewayapi.Gateway](t, gatewayText)},
		Services: map[gateway.Name]*corev1.Service{}, Secrets: map[gateway.Name]*corev1.Secret{},
	}
	for name, spec := range map[string]string{
		"web":   "{type: NodePort, ports: [{port: 80, nodePort: 30080}]}",
		"api":   "{type: NodePort, externalTrafficPolicy: Local, healthCheckNodePort: 31000, ports: [{port: 8080, nodePort: 30081}]}",
		"inner": "{type: ClusterIP, ports: [{port: 80}]}",
	} {
		s := read[corev1.Service](t, "metadata: {namespace: shop, name: "+name+"}\nspec: "+spec)
		o.Services[gateway.Name{Namespace: "shop", Name: name}] = &s
	}
	o.Secrets[gateway.Name{Namespace: "shop", Name: "wildcard"}] = secretOf(t, "wildcard", "*.example.com")
	o.Secrets[gateway.Name{Namespace: "shop", Name: "org"}] = secretOf(t, "org", "example.org")
	for i, text := range routes {
		r := read[gatewayapi.HTTPRoute](t, text)
		r.Namespace = "shop"
		r.CreationTimestamp = metav1.NewTime(time.Unix(int64(i), 0))
		if len(r.Spec.ParentRefs) == 0 {
			r.Spec.ParentRefs = []gatewayapi.ParentReference{{Name: "edge"}}
		}
		o.Routes = append(o.Routes, r)
	}
	return o
}

func one(t *testing.T, o gateway.Objects) gateway.Balancer {
	t.Helper()
	all := gateway.Translate(o)
	if len(all) != 1 {
		t.Fatalf("%d load balancers", len(all))
	}
	return all[0]
}

// lines are the routes, one in a line.
func lines(b gateway.Balancer) []string {
	var out []string
	for _, r := range b.Routes {
		line := fmt.Sprintf("%v %s %s%s", r.Ports, strings.Join(r.Match.Hostnames, ","), r.Match.Path.Value, map[string]string{"exact": " only"}[r.Match.Path.Type])
		for _, p := range r.Pools {
			line += fmt.Sprintf(" -> %s*%d", p.PoolID, p.Weight)
		}
		if r.Redirect != nil {
			line += fmt.Sprintf(" => %s %d", r.Redirect.Scheme, r.Redirect.Status)
		}
		if r.Respond != nil {
			line += fmt.Sprintf(" = %d", r.Respond.Status)
		}
		out = append(out, line)
	}
	return out
}

func TestTranslate(t *testing.T) {
	b := one(t, objects(t, edge, `
metadata: {name: redirect}
spec:
  parentRefs: [{name: edge, sectionName: http}]
  rules: [{filters: [{type: RequestRedirect, requestRedirect: {scheme: https, statusCode: 301}}]}]
`, `
metadata: {name: shop}
spec:
  hostnames: [shop.example.com]
  parentRefs: [{name: edge, sectionName: https}]
  rules:
  - backendRefs: [{name: web, port: 80, weight: 90}, {name: api, port: 8080, weight: 10}]
  - matches: [{path: {type: PathPrefix, value: /api/}}, {path: {type: Exact, value: /health}}]
    filters: [{type: RequestHeaderModifier, requestHeaderModifier: {set: [{name: X-Shop, value: '1'}], remove: [Cookie]}}]
    backendRefs: [{name: api, port: 8080}]
`, `
metadata: {name: everything}
spec:
  parentRefs: [{name: edge, port: 443}]
  rules: [{backendRefs: [{name: web, port: 80}]}]
`))
	want := []string{
		"[443] shop.example.com /health only -> shop/api:8080*1",
		"[443] shop.example.com /api -> shop/api:8080*1",
		"[443] shop.example.com / -> shop/web:80*90 -> shop/api:8080*10",
		"[443] example.org / -> shop/web:80*1",
		"[443] *.example.com / -> shop/web:80*1",
		"[80]  / => https 301",
	}
	if got := lines(b); !slices.Equal(got, want) {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
	if change := b.Routes[1].RequestHeaders; change == nil || change.Set["X-Shop"] != "1" || !slices.Equal(change.Remove, []string{"Cookie"}) {
		t.Errorf("the headers: %+v", change)
	}
	if len(b.Ports) != 2 || b.Ports[0].Number != 80 || b.Ports[1].Protocol != alb.HTTPS || len(b.Ports[1].Certificates) != 2 {
		t.Errorf("the ports: %+v", b.Ports)
	}
	if c := b.Certificates[gateway.Name{Namespace: "shop", Name: "org"}]; len(c.Fingerprint) != 64 || !slices.Equal(c.Hostnames, []string{"example.org"}) {
		t.Errorf("the certificate has %q, %q", c.Fingerprint, c.Hostnames)
	}
	members := b.Pools["shop/api:8080"].Members(map[string]string{"b": "10.0.0.2", "a": "10.0.0.1"})
	if len(members) != 2 || members[0] != (alb.Member{Name: "a", Address: "10.0.0.1", Port: 30081, MonitorPort: 31000}) {
		t.Errorf("the members: %+v", members)
	}
	if m := b.Pools["shop/api:8080"].Monitor(); m.Type != "HTTP" || m.Path != "/healthz" {
		t.Errorf("the nodes without a pod are not told from the others: %+v", m)
	}
	if b.Listeners[0].Routes != 1 || b.Listeners[1].Routes != 2 || b.Listeners[2].Routes != 1 {
		t.Errorf("the listeners: %+v", b.Listeners)
	}
}

func TestProblems(t *testing.T) {
	for name, c := range map[string]struct {
		route               string
		refused, unresolved string
		want                string
	}{
		"no service":      {"rules: [{backendRefs: [{name: nothing, port: 80}]}]", "", "BackendNotFound", "= 500"},
		"no such port":    {"rules: [{backendRefs: [{name: web, port: 81}]}]", "", "BackendNotFound", "= 500"},
		"no node port":    {"rules: [{backendRefs: [{name: inner, port: 80}]}]", "", "UnsupportedValue", "= 500"},
		"one of two":      {"rules: [{backendRefs: [{name: inner, port: 80}, {name: web, port: 80}]}]", "", "UnsupportedValue", "-> shop/web:80*1"},
		"other namespace": {"rules: [{backendRefs: [{name: web, namespace: kube-system, port: 80}]}]", "", "RefNotPermitted", "= 500"},
		"nothing":         {"rules: [{}]", "", "", "= 500"},
		"regex":           {"rules: [{matches: [{path: {type: RegularExpression, value: a+}}]}]", "UnsupportedValue", "", ""},
		"forwarded":       {"rules: [{filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: [x-forwarded-For]}}]}]", "UnsupportedValue", "", ""},
		"mirror":          {"rules: [{filters: [{type: RequestMirror, requestMirror: {backendRef: {name: web}}}]}]", "UnsupportedValue", "", ""},
		"foreign name":    {"hostnames: [example.net]\n  parentRefs: [{name: edge, sectionName: https}]", "NoMatchingListenerHostname", "", ""},
		"no listener":     {"parentRefs: [{name: edge, sectionName: nothing}]", "NoMatchingParent", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := one(t, objects(t, edge, "metadata: {name: r}\nspec:\n  "+c.route))
			if len(b.Attached) != 1 {
				t.Fatalf("%+v", b.Attached)
			}
			reason := func(p *gateway.Problem) string {
				if p == nil {
					return ""
				}
				if p.Message == "" {
					t.Error("no message")
				}
				return p.Reason
			}
			a := b.Attached[0]
			if reason(a.Refused) != c.refused || reason(a.Unresolved) != c.unresolved {
				t.Errorf("refused %+v, unresolved %+v", a.Refused, a.Unresolved)
			}
			got := strings.Join(lines(b), "\n")
			if c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Errorf("the routes are\n%s", got)
			}
		})
	}
}

func TestListeners(t *testing.T) {
	o := objects(t, `
metadata: {namespace: shop, name: edge}
spec:
  gatewayClassName: ovirt-alb
  listeners:
  - {name: tcp, protocol: TCP, port: 5432}
  - {name: lost, protocol: HTTPS, port: 8443, tls: {certificateRefs: [{name: nothing}]}}
  - {name: bad, protocol: HTTPS, port: 8444, tls: {certificateRefs: [{name: bad}]}}
  - {name: http, protocol: HTTP, port: 80, allowedRoutes: {namespaces: {from: All}}}
  - {name: twice, protocol: HTTPS, port: 80, tls: {certificateRefs: [{name: org}]}}
`, "metadata: {name: r}\nspec: {rules: [{backendRefs: [{name: web, port: 80}]}]}")
	o.Secrets[gateway.Name{Namespace: "shop", Name: "bad"}] = &corev1.Secret{Data: map[string][]byte{"tls.crt": []byte("the crt"), "tls.key": []byte("hunter2")}}
	o.Gateways = append(o.Gateways, read[gatewayapi.Gateway](t, "metadata: {name: foreign}\nspec: {gatewayClassName: cilium}"))
	b := one(t, o)
	want := []string{"UnsupportedProtocol", "InvalidCertificateRef", "InvalidCertificateRef", "", "ProtocolConflict"}
	for i, l := range b.Listeners {
		problem := l.Refused
		if problem == nil {
			problem = l.Unresolved
		}
		if problem == nil {
			problem = &gateway.Problem{}
		}
		if problem.Reason != want[i] || strings.Contains(problem.Message, "hunter2") {
			t.Errorf("%s: %+v", l.Name, problem)
		}
	}
	if len(b.Ports) != 1 || len(b.Routes) != 1 {
		t.Errorf("%+v, %+v", b.Ports, b.Routes)
	}

	g := &o.Gateways[0]
	if !b.SetStatus(g, gateway.Outcome{Address: "203.0.113.9", Ready: true}) {
		t.Error("the status is not new")
	}
	if b.SetStatus(g, gateway.Outcome{Address: "203.0.113.9", Ready: true}) {
		t.Error("the same status is new")
	}
	if !meta.IsStatusConditionTrue(g.Status.Conditions, "Accepted") || !meta.IsStatusConditionTrue(g.Status.Conditions, "Programmed") ||
		g.Status.Addresses[0].Value != "203.0.113.9" || g.Status.Listeners[3].AttachedRoutes != 1 ||
		!meta.IsStatusConditionFalse(g.Status.Listeners[0].Conditions, "Accepted") || !meta.IsStatusConditionFalse(g.Status.Listeners[1].Conditions, "ResolvedRefs") {
		t.Errorf("%+v", g.Status)
	}
	r := &o.Routes[0]
	r.Status.Parents = []gatewayapi.RouteParentStatus{{ControllerName: "somebody.else/gateway"}}
	if !gateway.SetRouteStatus(r, []gateway.Balancer{b}) || gateway.SetRouteStatus(r, []gateway.Balancer{b}) {
		t.Error("the status of the route")
	}
	if len(r.Status.Parents) != 2 || !meta.IsStatusConditionTrue(r.Status.Parents[1].Conditions, "Accepted") {
		t.Errorf("%+v", r.Status.Parents)
	}
}

// Who may connect: what cannot be read opens nothing.
func TestAllowed(t *testing.T) {
	for list, want := range map[string]string{
		"203.0.113.7/24, 10.0.0.1,203.0.113.0/24": "10.0.0.1/32 203.0.113.0/24", "0.0.0.0/0": "0.0.0.0/0",
		"": "closed", "10.0.0.0/8,": "closed", "office": "closed", "10.0.0.0/33": "closed", "2001:db8::/32": "closed", "::1": "closed",
	} {
		o := objects(t, edge)
		o.Gateways[0].Annotations = map[string]string{gateway.AllowedCIDRs: list}
		b := one(t, o)
		got := strings.Join(b.Allowed, " ")
		if b.Closed != "" {
			got = "closed"
		}
		if got != want || b.Closed != "" && len(b.Allowed) != 0 {
			t.Errorf("%q: %q %q", list, b.Allowed, b.Closed)
		}
	}
	if b := one(t, objects(t, edge)); b.Allowed != nil || b.Closed != "" {
		t.Errorf("without the annotation: %q %q", b.Allowed, b.Closed)
	}
}

// A route of another namespace comes in only where the listener lets it.
func TestNamespaces(t *testing.T) {
	route := "metadata: {name: r}\nspec: {parentRefs: [{name: edge, namespace: shop}], rules: [{backendRefs: [{name: web, port: 80}]}]}"
	for from, allowed := range map[string]bool{"Same": false, "All": true, "Selector": false} {
		o := objects(t, "metadata: {namespace: shop, name: edge}\nspec: {gatewayClassName: ovirt-alb, listeners: [{name: http, protocol: HTTP, port: 80, allowedRoutes: {namespaces: {from: "+from+"}}}]}", route)
		o.Routes[0].Namespace = "elsewhere"
		if a := one(t, o).Attached[0]; (a.Refused == nil) != allowed {
			t.Errorf("%s: %+v", from, a.Refused)
		}
	}
}
