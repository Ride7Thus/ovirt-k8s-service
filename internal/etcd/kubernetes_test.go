package etcd_test

import (
	"bytes"
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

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
	members := func(want int) []etcd.Member {
		t.Helper()
		members, err := etcd.Members(t.Context(), dial, config)
		if err != nil || len(members) != want || !slices.ContainsFunc(members, func(m etcd.Member) bool { return !m.Learner && m.Name != "" }) {
			t.Fatalf("%+v %v", members, err)
		}
		return members
	}
	members(1)
	// what a kubeadm leaves that fails before its etcd runs
	secure := config.Clone()
	secure.ServerName = "localhost"
	conn, err := grpc.NewClient(c.Etcd, grpc.WithTransportCredentials(credentials.NewTLS(secure)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	added, err := etcdserverpb.NewClusterClient(conn).MemberAdd(t.Context(),
		&etcdserverpb.MemberAddRequest{PeerURLs: []string{"https://127.0.0.1:1"}, IsLearner: true})
	if err != nil {
		t.Fatal(err)
	}
	id := added.GetMember().GetID()
	if all := members(2); !slices.Contains(all, etcd.Member{ID: id, Learner: true}) {
		t.Errorf("%+v", all)
	}
	for range 2 {
		if err := etcd.Remove(t.Context(), dial, config, id); err != nil {
			t.Fatal(err)
		}
		members(1)
	}

	config.Certificates = nil
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := etcd.Snapshot(ctx, dial, config, &data); err == nil {
		t.Error("etcd lets in anybody")
	}
}
