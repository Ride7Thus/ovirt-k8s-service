// Package etcd talks to the etcd of a cluster.
package etcd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Dial makes a connection to etcd.
type Dial func(ctx context.Context) (net.Conn, error)

// maxMessage has room for a piece of a snapshot
const maxMessage = 16 << 20

// Snapshot writes all data of a cluster to w, in the form `etcdutl snapshot restore` takes, and returns
// its size. When it returns an error, w has nothing that can be used.
func Snapshot(ctx context.Context, dial Dial, config *tls.Config, w io.Writer) (int64, error) {
	config = config.Clone()
	// the certificate kubeadm makes for etcd has it
	config.ServerName = "localhost"
	conn, err := grpc.NewClient("passthrough:///etcd", grpc.WithTransportCredentials(credentials.NewTLS(config)),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessage)), grpc.WithNoProxy())
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := etcdserverpb.NewMaintenanceClient(conn).Snapshot(ctx, &etcdserverpb.SnapshotRequest{})
	if err != nil {
		return 0, fmt.Errorf("the snapshot of etcd: %w", err)
	}
	check := &checksum{hash: sha256.New()}
	var size int64
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("the snapshot of etcd: %w", err)
		}
		check.add(part.GetBlob())
		n, err := w.Write(part.GetBlob())
		if err != nil {
			return 0, err
		}
		size += int64(n)
	}
	if !check.ok() {
		return 0, errors.New("the snapshot of etcd is not complete")
	}
	return size, nil
}

// checksum compares the end of a stream, a SHA-256, with what came before it.
type checksum struct {
	hash hash.Hash
	end  []byte
}

func (c *checksum) add(data []byte) {
	c.end = append(c.end, data...)
	if over := len(c.end) - sha256.Size; over > 0 {
		c.hash.Write(c.end[:over])
		c.end = append(c.end[:0], c.end[over:]...)
	}
}

func (c *checksum) ok() bool { return bytes.Equal(c.hash.Sum(nil), c.end) }
