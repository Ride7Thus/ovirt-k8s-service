package controller

import (
	"context"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/link"
)

// driver gives a cluster that works the driver of its persistent volumes, once for every start of this
// service and whenever its manifest changes. Without storage domains there is none; a cluster that has
// one keeps it.
func (p *pass) driver(ctx context.Context, api Kubernetes) error {
	if len(p.Settings.Volumes.StorageDomains) == 0 {
		return nil
	}
	in, err := p.enter(ctx)
	if err != nil {
		return err
	}
	manifest, err := addons.Volumes{
		URL: in.url() + "/csi/v1/clusters/" + p.cluster.ID.String(), IP: in.ip.String(), Host: link.Name,
		CA: p.Settings.Authority, Driver: p.Settings.Volumes.DriverImage,
	}.Manifest()
	if err != nil {
		return err
	}
	p.mu.Lock()
	done := p.drivers[p.cluster.ID] == string(manifest)
	p.mu.Unlock()
	if done {
		return nil
	}
	if err := api.InstallVolumes(ctx, manifest); err != nil {
		return err
	}
	p.setDriver(string(manifest))
	p.log.Info("the cluster has the driver of the persistent volumes")
	return nil
}

// setDriver remembers the manifest the cluster has, "" when that is not known: another control plane may
// go on with older data.
func (p *pass) setDriver(manifest string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if manifest == "" {
		delete(p.drivers, p.cluster.ID)
		delete(p.classes, p.cluster.ID)
		return
	}
	p.drivers[p.cluster.ID] = manifest
}
