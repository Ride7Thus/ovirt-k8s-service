package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

const (
	// etcdDirectory is where kubeadm has the data of etcd
	etcdDirectory = "/var/lib/etcd"
	// restoredFile on the data disk has the id of the snapshot its data was made from
	restoredFile = "ovks-restored"
	snapshotFile = "ovks-snapshot.db"
	restoringDir = "ovks-restoring"
	etcdPeerPort = "2380"

	restoreTimeout = 20 * time.Minute
	// bumpRevision is more changes than a cluster makes between two backups. The clients of the API have
	// seen later revisions than the snapshot has: they must not take the old ones for new
	bumpRevision = "1000000000"
)

// restoreHere restores a snapshot on the disk of the VM.
func (j *joining) restoreHere(ctx context.Context, snapshot openapi.DataSnapshot, node string) error {
	if err := os.MkdirAll(j.path(etcdDirectory), 0o700); err != nil {
		return err
	}
	return j.restore(ctx, etcdDirectory, snapshot, node)
}

// restore makes the data of etcd on the disk from a snapshot, once: what has been written since the
// first time stays.
func (j *joining) restore(ctx context.Context, path string, snapshot openapi.DataSnapshot, node string) error {
	disk, id := j.path(path), snapshot.ID.String()
	marker := filepath.Join(disk, restoredFile)
	done, err := os.ReadFile(marker) // #nosec G304 -- on the disk of the cluster
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	clean := func() error {
		return errors.Join(os.RemoveAll(filepath.Join(disk, restoringDir)), os.RemoveAll(filepath.Join(disk, snapshotFile)))
	}
	if strings.TrimSpace(string(done)) == id {
		return clean()
	}
	if err := errors.Join(clean(), os.RemoveAll(filepath.Join(disk, etcdData))); err != nil {
		return err
	}
	j.progress(ctx, "the backup is being restored")
	if err := j.server.download(ctx, "/node/v1/snapshot", openapi.BootstrapRequest{VMID: j.who.VMID, BootstrapKey: j.state.Key},
		filepath.Join(disk, snapshotFile), snapshot.SizeBytes, snapshot.Sha256); err != nil {
		return err
	}
	image, err := j.etcdImage(ctx)
	if err != nil {
		return err
	}
	// the nodes that join later take from the data where this one is
	address, err := j.Address()
	if err != nil {
		return fmt.Errorf("the address of this VM: %w", err)
	}
	peer := "https://" + net.JoinHostPort(address.String(), etcdPeerPort)
	running, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	// the program is in the image of etcd, which every control plane node has
	output, err := j.Run(running, "ctr", "-n", "k8s.io", "run", "--rm", "--mount", "type=bind,src="+path+",dst=/data,options=rbind:rw",
		image, "ovks-restore", "etcdutl", "snapshot", "restore", "/data/"+snapshotFile, "--data-dir", "/data/"+restoringDir,
		"--name", node, "--initial-cluster", node+"="+peer, "--initial-advertise-peer-urls", peer,
		"--bump-revision", bumpRevision, "--mark-compacted")
	if err != nil {
		return fmt.Errorf("%s: %w", tail(strings.TrimSpace(output)), err)
	}
	if err := os.Rename(filepath.Join(disk, restoringDir, etcdData), filepath.Join(disk, etcdData)); err != nil {
		return err
	}
	if err := errors.Join(syncDirectory(disk), writeFile(marker, []byte(id+"\n"), 0o600)); err != nil {
		return err
	}
	return clean()
}

func (j *joining) etcdImage(ctx context.Context) (string, error) {
	output, err := j.Run(ctx, "ctr", "-n", "k8s.io", "images", "list", "-q")
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(output), err)
	}
	for line := range strings.Lines(output) {
		if name := strings.TrimSpace(line); strings.Contains(name, "/etcd:") {
			return name, nil
		}
	}
	return "", errors.New("this VM has no image of etcd")
}
