package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/link"
)

// localAPI is the Kubernetes API of this VM.
const localAPI = "127.0.0.1:6443"

// linked is what a control plane node needs to connect to the service. It has no secret, and stays.
type linked struct {
	// Address is host:port; Name is the one in the certificate of the service
	Address string    `json:"address"`
	Name    string    `json:"name"`
	Cluster uuid.UUID `json:"cluster_id"`
	Node    string    `json:"node"`
}

// startLink starts the unit that connects to the service: it reaches the API of the cluster only this
// way, and has to do so before this VM can be a node.
func (j *joining) startLink(ctx context.Context, config openapi.BootstrapConfig) error {
	if j.who.Address == "" {
		return nil
	}
	server, err := url.Parse(j.who.Server)
	if err != nil {
		return err
	}
	data, err := json.Marshal(linked{Address: j.who.Address, Name: server.Hostname(), Cluster: config.ClusterID, Node: config.NodeName})
	if err != nil {
		return err
	}
	if err := writeFile(j.path(linkPath), data, 0o600); err != nil {
		return err
	}
	if output, err := j.Run(ctx, "systemctl", "enable", "--now", linkUnit); err != nil {
		return fmt.Errorf("%s does not start: %w: %s", linkUnit, err, strings.TrimSpace(output))
	}
	return nil
}

// Link keeps the connection of a control plane node to the service until ctx is done.
func (a *Agent) Link(ctx context.Context) error {
	var to linked
	if err := readJSON(a.path(linkPath), &to); err != nil {
		return err
	}
	if _, _, err := net.SplitHostPort(to.Address); err != nil || to.Name == "" || to.Node == "" || to.Cluster == uuid.Nil {
		return errors.New(a.path(linkPath) + " does not tell where the service is, or which node this is")
	}
	pool, err := authorities(a.path(caPath))
	if err != nil {
		return err
	}
	(&link.Client{
		Address: to.Address, Name: to.Name, Authorities: pool, Cluster: to.Cluster, Node: to.Node,
		KeyFile: a.path(keyPath), API: localAPI, Logger: a.Logger,
	}).Run(ctx)
	return nil
}
