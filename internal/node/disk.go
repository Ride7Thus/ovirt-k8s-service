package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

const (
	devicesPath = "/dev/disk/by-id"
	unitsPath   = "/etc/systemd/system"
	fileSystem  = "ext4"
	// etcdData is what etcd has in its directory
	etcdData = "member"
	// nothingFound is the exit status of blkid for a disk without anything it knows
	nothingFound = 2

	// the disk may have been attached a moment ago
	deviceTimeout = 2 * time.Minute
	devicePause   = 2 * time.Second
)

// simplePath is one whose unit has the same name with "-" for "/".
var simplePath = regexp.MustCompile(`^(/[a-z0-9]+)+$`)

// mount makes the disk with the data of the cluster available, now and after every start of the VM. It
// may be asked for again. A disk that should have data and has none is an error: kubeadm would make a
// new, empty cluster with the name of the old one.
func (j *joining) mount(ctx context.Context, disk openapi.DataDisk, node string) error {
	if !simplePath.MatchString(disk.Path) {
		return fmt.Errorf("the service wants a disk at %q", disk.Path)
	}
	device, err := j.device(ctx, disk.ID)
	if err != nil {
		return err
	}
	has, err := j.contents(ctx, device)
	if err != nil {
		return err
	}
	id := disk.ID.String()
	switch {
	case has["TYPE"] == fileSystem && strings.EqualFold(has["UUID"], id):
	case len(has) == 0 && (disk.MayBeEmpty || disk.Snapshot != nil):
		// the file system is found by the id of the disk, whatever bus it is on
		if output, err := j.Run(ctx, "mkfs.ext4", "-q", "-U", id, device); err != nil {
			return fmt.Errorf("%s: %w", strings.TrimSpace(output), err)
		}
	case len(has) == 0:
		return errors.New("the disk " + id + " should have the data of the cluster and is empty")
	default:
		return fmt.Errorf("the disk %s has something else on it: %s %s", id, has["TYPE"], has["PTTYPE"])
	}

	unit := strings.ReplaceAll(disk.Path[1:], "/", "-") + ".mount"
	// without the disk etcd would start with an empty directory: the kubelet, which starts it, waits
	text := `# Written by ovks-node: the data of the Kubernetes cluster
[Unit]
Description=Data of the Kubernetes cluster
Before=kubelet.service

[Mount]
What=/dev/disk/by-uuid/` + id + `
Where=` + disk.Path + `
Type=` + fileSystem + `
Options=noatime

[Install]
RequiredBy=kubelet.service
`
	if err := writeFile(j.path(filepath.Join(unitsPath, unit)), []byte(text), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", unit}} {
		if output, err := j.Run(ctx, "systemctl", args...); err != nil {
			return fmt.Errorf("%s: %w", strings.TrimSpace(output), err)
		}
	}
	if err := os.Chmod(j.path(disk.Path), 0o700); err != nil { // #nosec G302 -- a directory, as etcd wants it
		return err
	}
	if disk.Snapshot != nil {
		if err := j.restore(ctx, disk.Path, *disk.Snapshot, node); err != nil {
			return fmt.Errorf("the backup: %w", err)
		}
	}
	if _, err := os.Stat(filepath.Join(j.path(disk.Path), etcdData)); err != nil && !disk.MayBeEmpty {
		return errors.New("the disk " + id + " should have the data of the cluster and has none")
	}
	return nil
}

// device waits for a disk with a serial number.
func (j *joining) device(ctx context.Context, id uuid.UUID) (string, error) {
	for waited := time.Duration(0); ; waited += devicePause {
		found, err := filepath.Glob(filepath.Join(j.path(devicesPath), "*"+id.String()))
		if err != nil {
			return "", err
		}
		if len(found) > 0 {
			return found[0], nil
		}
		if waited >= deviceTimeout {
			return "", fmt.Errorf("this VM does not see the disk %s", id)
		}
		if !j.Sleep(ctx, devicePause) {
			return "", context.Cause(ctx)
		}
	}
}

// contents tells what is on a disk as blkid does, nothing for an empty one.
func (j *joining) contents(ctx context.Context, device string) (map[string]string, error) {
	output, err := j.Run(ctx, "blkid", "-p", "-o", "export", device)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == nothingFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.TrimSpace(output), err)
	}
	has := map[string]string{}
	for line := range strings.Lines(output) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok && key != "DEVNAME" {
			has[key] = value
		}
	}
	return has, nil
}
