package kube

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	constants "k8s.io/apimachinery/pkg/util/portforward"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

type secrets map[string]secret.Text

func (s secrets) ClusterSecret(_ context.Context, _ uuid.UUID, name string) (secret.Text, error) {
	if value, ok := s[name]; ok {
		return value, nil
	}
	return secret.Text{}, store.ErrNotFound
}

func (s secrets) AddClusterSecret(_ context.Context, _ uuid.UUID, name string, value secret.Text) (secret.Text, error) {
	s[name] = value
	return value, nil
}

// The way to etcd is the one of all requests: nothing connects to the address of the cluster.
func TestForwardGoesThrough(t *testing.T) {
	cluster := uuid.New()
	authorities, err := pki.Ensure(t.Context(), secrets{}, cluster)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/kube-system/pods/etcd-one/portforward" || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("%s with %d certificates", r.URL, len(r.TLS.PeerCertificates))
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{constants.WebsocketsSPDYTunnelingPrefix + portforward.PortForwardProtocolV1Name}}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		connection, err := spdy.NewServerConnection(portforward.NewTunnelingConnection("server", conn), func(s httpstream.Stream, replied <-chan struct{}) error {
			go func() {
				<-replied
				if s.Headers().Get(corev1.StreamType) == corev1.StreamTypeData {
					_, _ = io.WriteString(s, "port "+s.Headers().Get(corev1.PortHeader))
				}
				_ = s.Close()
			}()
			return nil
		})
		if err != nil {
			t.Error(err)
			return
		}
		<-connection.CloseChan()
	}))
	api.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	api.StartTLS()
	defer api.Close()

	asked := uuid.Nil
	through := Through(func(c uuid.UUID) Dial {
		asked = c
		return func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
		}
	})
	// nobody answers at this address
	c, err := through.Connect("https://192.0.2.1:6443", authorities)
	if err != nil {
		t.Fatal(err)
	}
	c.config.Insecure, c.config.CAData = true, nil
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := c.forward(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "etcd-one", Namespace: "kube-system"}}, etcdPort)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err != nil || string(got) != "port 2379" || asked != cluster {
		t.Errorf("%q, %v, through %s", got, err, asked)
	}
	if err := conn.Close(); err != nil && !strings.Contains(err.Error(), "closed") {
		t.Error(err)
	}
}
