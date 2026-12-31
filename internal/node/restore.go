package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

const (
	// restoredFile on the data disk has the id of the snapshot its data was made from
	restoredFile = "ovks-restored"
	snapshotFile = "ovks-snapshot.db"
	restoringDir = "ovks-restoring"

	restoreTimeout = 20 * time.Minute
	// bumpRevision is more changes than a cluster makes between two backups. The clients of the API have
	// seen later revisions than the snapshot has: they must not take the old ones for new
	bumpRevision = "1000000000"
)

// restore makes the data of etcd on the disk from a snapshot, once: what has been written since the
// first time stays.
func (j *joining) restore(ctx context.Context, path string, snapshot openapi.DataSnapshot) error {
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
	running, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	// the program is in the image of etcd, which every control plane node has. The names in the data do
	// not matter: a member that is alone does not look for others
	output, err := j.Run(running, "ctr", "-n", "k8s.io", "run", "--rm", "--mount", "type=bind,src="+path+",dst=/data,options=rbind:rw",
		image, "ovks-restore", "etcdutl", "snapshot", "restore", "/data/"+snapshotFile, "--data-dir", "/data/"+restoringDir,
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
