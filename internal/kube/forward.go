package kube

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	constants "k8s.io/apimachinery/pkg/util/portforward"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
)

const (
	etcdPort = 2379
	// podTimeout is for the connection to one of several pods
	podTimeout = 5 * time.Second
	// bufferSize is the one client-go has
	bufferSize = 33 << 10
)

// ErrNoEtcd tells that no pod of etcd is ready.
var ErrNoEtcd = errors.New("no etcd of the cluster is ready")

// Snapshot writes all data of the cluster to w and returns its size. Nobody outside of the nodes reaches
// etcd: the way leads through the API to the kubelet, as `kubectl port-forward` goes.
func (c *Cluster) Snapshot(ctx context.Context, w io.Writer) (int64, error) {
	dial, config, err := c.etcd(ctx, "")
	if err != nil {
		return 0, err
	}
	return etcd.Snapshot(ctx, dial, config, w)
}

// etcd returns the way to an etcd that is ready: to the one on the node last only if no other answers. For
// most of a minute the pod of a node that is lost counts as ready, too.
func (c *Cluster) etcd(ctx context.Context, last string) (etcd.Dial, *tls.Config, error) {
	pods, err := c.api.CoreV1().Pods(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: "component=etcd,tier=control-plane"})
	if err != nil {
		return nil, nil, fmt.Errorf("the pods of etcd: %w", err)
	}
	ready := slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool {
		return p.DeletionTimestamp != nil || !slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
	})
	if len(ready) == 0 {
		return nil, nil, ErrNoEtcd
	}
	slices.SortStableFunc(ready, func(a, b corev1.Pod) int {
		switch last {
		case a.Spec.NodeName:
			return 1
		case b.Spec.NodeName:
			return -1
		}
		return 0
	})
	config, err := c.authorities.EtcdClient(certificateTTL)
	return func(ctx context.Context) (net.Conn, error) {
		var errs []error
		for i := range ready {
			conn, err := c.tryPod(ctx, &ready[i])
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}, config, err
}

func (c *Cluster) tryPod(ctx context.Context, pod *corev1.Pod) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, podTimeout)
	defer cancel()
	return c.forward(ctx, pod, etcdPort)
}

// EtcdMembers returns the members of etcd.
func (c *Cluster) EtcdMembers(ctx context.Context) ([]etcd.Member, error) {
	dial, config, err := c.etcd(ctx, "")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*timeout)
	defer cancel()
	return etcd.Members(ctx, dial, config)
}

// RemoveEtcdMember takes a member out of etcd: it asks another one, if there is any.
func (c *Cluster) RemoveEtcdMember(ctx context.Context, member etcd.Member) error {
	dial, config, err := c.etcd(ctx, member.Name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*timeout)
	defer cancel()
	return etcd.Remove(ctx, dial, config, member.ID)
}

// forward connects to a port of a pod.
func (c *Cluster) forward(ctx context.Context, pod *corev1.Pod, port int) (net.Conn, error) {
	address := c.api.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("portforward").URL()
	type answer struct {
		conn net.Conn
		err  error
	}
	answers := make(chan answer, 1)
	go func() {
		conn, err := c.connectPort(ctx, address, port)
		answers <- answer{conn, err}
	}()
	select {
	case a := <-answers:
		if a.err != nil {
			return nil, fmt.Errorf("the way to the pod %s: %w", pod.Name, a.err)
		}
		return a.conn, nil
	case <-ctx.Done():
		go func() {
			if a := <-answers; a.conn != nil {
				_ = a.conn.Close()
			}
		}()
		return nil, context.Cause(ctx)
	}
}

// tunnel opens a connection for streams to a pod. The dialer of client-go for it does not know Dial of its
// configuration: it would go to the address itself.
func (c *Cluster) tunnel(ctx context.Context, address *url.URL) (httpstream.Connection, error) {
	const protocol = constants.WebsocketsSPDYTunnelingPrefix + portforward.PortForwardProtocolV1Name
	trust, err := rest.TLSConfigFor(c.config)
	if err != nil {
		return nil, err
	}
	dialer := websocket.Dialer{
		NetDialContext: c.config.Dial, TLSClientConfig: trust, HandshakeTimeout: timeout, Subprotocols: []string{protocol},
		ReadBufferSize: bufferSize, WriteBufferSize: bufferSize,
	}
	to := *address
	to.Scheme = "wss"
	conn, response, err := dialer.DialContext(ctx, to.String(), nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		if response != nil {
			err = fmt.Errorf("%w (%s)", err, response.Status)
		}
		return nil, err
	}
	if conn.Subprotocol() != protocol {
		_ = conn.Close()
		return nil, errors.New("the API cannot forward ports through a websocket")
	}
	return spdy.NewClientConnectionWithPings(portforward.NewTunnelingConnection("client", conn), portforward.PingPeriod)
}

func (c *Cluster) connectPort(ctx context.Context, address *url.URL, port int) (net.Conn, error) {
	connection, err := c.tunnel(ctx, address)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set(corev1.PortHeader, strconv.Itoa(port))
	headers.Set(corev1.PortForwardRequestIDHeader, "0")
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	problems, err := connection.CreateStream(headers)
	if err != nil {
		return nil, errors.Join(err, connection.Close())
	}
	// nothing is sent on it
	_ = problems.Close()
	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	data, err := connection.CreateStream(headers)
	if err != nil {
		return nil, errors.Join(err, connection.Close())
	}
	go func() {
		// the kubelet tells here why it cannot connect; the data would never come
		if message, _ := io.ReadAll(io.LimitReader(problems, 1<<10)); len(message) > 0 {
			_ = connection.Close()
		}
	}()
	return &podConn{Stream: data, connection: connection}, nil
}

// podConn is a net.Conn over the API of a cluster. It has no deadlines: its user has a context.
type podConn struct {
	httpstream.Stream
	connection httpstream.Connection
}

type podAddress struct{}

func (podAddress) Network() string { return "pod" }
func (podAddress) String() string  { return "pod" }

func (c *podConn) Close() error                     { return c.connection.Close() }
func (c *podConn) LocalAddr() net.Addr              { return podAddress{} }
func (c *podConn) RemoteAddr() net.Addr             { return podAddress{} }
func (c *podConn) SetDeadline(time.Time) error      { return nil }
func (c *podConn) SetReadDeadline(time.Time) error  { return nil }
func (c *podConn) SetWriteDeadline(time.Time) error { return nil }
