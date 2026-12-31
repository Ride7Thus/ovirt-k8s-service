// Snapshot backs up the cluster of a control plane node as the service does, over the API of the cluster:
// for `make test-node-restore`, which runs it in the VM.
//
//	snapshot https://<address>:6443 > file
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// node has the authorities of the cluster in the files of kubeadm.
type node struct{}

func (node) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	bundle := map[string]map[string]string{}
	for name, files := range map[string][2]string{
		"cluster": {"ca.crt", "ca.key"}, "front_proxy": {"front-proxy-ca.crt", "front-proxy-ca.key"},
		"etcd": {"etcd/ca.crt", "etcd/ca.key"}, "service_account": {"sa.pub", "sa.key"},
	} {
		bundle[name] = map[string]string{}
		for i, part := range []string{"public", "private"} {
			data, err := os.ReadFile(filepath.Join("/etc/kubernetes/pki", files[i]))
			if err != nil {
				return secret.Text{}, err
			}
			bundle[name][part] = string(data)
		}
	}
	data, err := json.Marshal(bundle)
	return secret.New(string(data)), err
}

func (n node) AddClusterSecret(ctx context.Context, id uuid.UUID, name string, _ secret.Text) (secret.Text, error) {
	return n.ClusterSecret(ctx, id, name)
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	authorities, err := pki.Load(ctx, node{}, uuid.Nil)
	if err != nil {
		return err
	}
	cluster, err := kube.Connect(os.Args[1], authorities)
	if err != nil {
		return err
	}
	size, err := cluster.Snapshot(ctx, os.Stdout)
	if err == nil {
		fmt.Fprintln(os.Stderr, size, "bytes")
	}
	return err
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
