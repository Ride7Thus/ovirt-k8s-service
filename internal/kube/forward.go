package kube

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
)

const etcdPort = 2379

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

// etcd returns the way to an etcd that is ready, to the one on the node last only if there is no other.
func (c *Cluster) etcd(ctx context.Context, last string) (etcd.Dial, *tls.Config, error) {
	pods, err := c.api.CoreV1().Pods(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{LabelSelector: "component=etcd,tier=control-plane"})
	if err != nil {
		return nil, nil, fmt.Errorf("the pods of etcd: %w", err)
	}
	var pod *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		ready := p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
		if ready && (pod == nil || pod.Spec.NodeName == last) {
			pod = p
		}
	}
	if pod == nil {
		return nil, nil, ErrNoEtcd
	}
	config, err := c.authorities.EtcdClient(certificateTTL)
	return func(ctx context.Context) (net.Conn, error) { return c.forward(ctx, pod, etcdPort) }, config, err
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
	config := rest.CopyConfig(c.config)
	// it is for one request, and this one stays
	config.Timeout = 0
	if config.Dial == nil {
		config.Dial = (&net.Dialer{Timeout: timeout}).DialContext
	}
	dialer, err := portforward.NewSPDYOverWebsocketDialerForStreaming(address, config)
	if err != nil {
		return nil, err
	}
	type answer struct {
		conn net.Conn
		err  error
	}
	answers := make(chan answer, 1)
	go func() {
		conn, err := connectPort(dialer, port)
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

func connectPort(dialer httpstream.Dialer, port int) (net.Conn, error) {
	connection, _, err := dialer.Dial(portforward.PortForwardProtocolV1Name)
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
