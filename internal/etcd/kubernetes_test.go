package etcd_test

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kubetest"
)

func TestKubernetes(t *testing.T) {
	t.Parallel()
	c := kubetest.Start(t)
	const mark = "found-in-the-snapshot"
	if output, err := c.Root(t, "create", "configmap", mark, "-n", "kube-system"); err != nil {
		t.Fatal(output)
	}
	config, err := c.Bundle.EtcdClient(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "tcp", c.Etcd) }
	var data bytes.Buffer
	size, err := etcd.Snapshot(t.Context(), dial, config, &data)
	if err != nil || size != int64(data.Len()) || size%512 != 32 || !bytes.Contains(data.Bytes(), []byte(mark)) {
		t.Errorf("%d bytes, %d told: %v", data.Len(), size, err)
	}
	config.Certificates = nil
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := etcd.Snapshot(ctx, dial, config, &data); err == nil {
		t.Error("etcd lets in anybody")
	}
}
