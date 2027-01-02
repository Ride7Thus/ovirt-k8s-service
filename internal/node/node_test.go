package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/httpapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	instanceToken = "instance-token"
	joinToken     = "abcdef.0123456789abcdef"
	hostsBefore   = "127.0.0.1 localhost\n10.0.0.9 mine\n"
)

// machine is a VM and the service it asks, by the handler of the real one. The disk of the VM
// outlives a power cut, the agent does not.
type machine struct {
	t      *testing.T
	root   string
	vm     uuid.UUID
	action openapi.BootstrapAction
	logs   bytes.Buffer

	mu sync.Mutex
	// answers come before the usual ones
	answers []error
	key     string
	reports []openapi.NodeReport

	// kubeadmFails so many times
	kubeadmFails int
	// disk has the data of etcd; onDisk is what blkid tells about it, data is what etcd has there
	disk *openapi.DataDisk
	// backup is restored on the disk of the VM itself
	backup       *openapi.DataSnapshot
	onDisk       string
	data         bool
	used, joined bool
	// snapshot is what the service gives; restores counts how often it was used
	snapshot              string
	restores              int
	runs, resets, disable int
	links                 int
	sleeps                []time.Duration

	// cutAt is the event at which the power goes, before it or after
	events, cutAt int
	after         bool
	off           context.CancelFunc
}

var clusterID = uuid.New()

func newMachine(t *testing.T, action openapi.BootstrapAction) *machine {
	t.Helper()
	m := &machine{t: t, root: t.TempDir(), vm: uuid.New(), action: action, cutAt: -1}
	handler, err := httpapi.New(httpapi.Options{
		Logger: logging.Discard(), Nodes: m, Authenticators: map[string]httpapi.Authenticator{"instanceToken": httpapi.InstanceToken},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.StripPrefix("/api", handler))
	t.Cleanup(server.Close)
	m.put(caPath, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	m.point(server.URL + "/api")
	m.put(hostsPath, hostsBefore)
	return m
}

func (m *machine) point(server string) { m.pointTo(server, "") }

func (m *machine) pointTo(server, address string) {
	m.t.Helper()
	text, err := json.Marshal(map[string]string{
		"server": server, "address": address, "vm_id": m.vm.String(), "vm_name": "prod-1", "instance_token": instanceToken,
	})
	if err != nil {
		m.t.Fatal(err)
	}
	m.put(pointerPath, string(text))
}

func (m *machine) put(name, content string) {
	m.t.Helper()
	path := filepath.Join(m.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) read(name string) string {
	data, err := os.ReadFile(filepath.Join(m.root, name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.t.Error(err)
	}
	return string(data)
}

func (m *machine) exists(name string) bool {
	_, err := os.Stat(filepath.Join(m.root, name))
	return err == nil
}

// start boots the VM and runs the agent until it ends or the power goes.
func (m *machine) start() error {
	m.t.Helper()
	ctx, cancel := context.WithCancel(m.t.Context())
	defer cancel()
	m.off = cancel
	_ = os.RemoveAll(filepath.Join(m.root, "/run"))
	logger, err := logging.New(&m.logs, "debug")
	if err != nil {
		m.t.Fatal(err)
	}
	agent := &Agent{Root: m.root, Logger: logger, Run: m.program, Sleep: func(ctx context.Context, d time.Duration) bool {
		m.sleeps = append(m.sleeps, d)
		return ctx.Err() == nil
	}, Address: func() (net.IP, error) { return net.ParseIP("10.0.0.7"), nil }}
	return agent.Join(ctx)
}

var errPower = errors.New("the power is gone")

// event does something, unless the power goes before. half is done when it goes in the middle.
func (m *machine) event(do func() error) error {
	n := m.events
	m.events++
	if n == m.cutAt && !m.after {
		m.off()
		return errPower
	}
	err := do()
	if n == m.cutAt {
		m.off()
		return errPower
	}
	return err
}

func (m *machine) Bootstrap(_ context.Context, vm uuid.UUID, key, token secret.Text) (*openapi.BootstrapConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == "" {
		m.key = key.Reveal()
	}
	if vm != m.vm || token.Reveal() != instanceToken || key.Reveal() != m.key {
		m.t.Errorf("the VM %s, its token or key is another one", vm)
	}
	if len(m.answers) > 0 {
		err := m.answers[0]
		m.answers = m.answers[1:]
		return nil, err
	}
	config := &openapi.BootstrapConfig{
		Action: m.action, NodeName: "prod-1", ProviderID: "ovirt://" + vm.String(), KubeadmConfig: "token: " + joinToken + "\n",
		Hosts: []openapi.HostsEntry{{IP: "10.0.0.2", Names: []string{"api.internal"}}}, HostsAfter: []openapi.HostsEntry{},
		ClusterID: clusterID, Files: []openapi.BootstrapFile{}, DataDisk: m.disk, Snapshot: m.backup,
	}
	if m.action != openapi.BootstrapActionJoin {
		config.Files = []openapi.BootstrapFile{
			{Path: "/etc/kubernetes/pki/ca.key", Mode: "0600", Content: "private"},
			{Path: "/etc/kubernetes/pki/etcd/ca.crt", Mode: "0644", Content: "public"},
		}
	}
	if m.action == openapi.BootstrapActionJoinControlPlane {
		config.HostsAfter = []openapi.HostsEntry{{IP: "127.0.0.1", Names: []string{"api.internal"}}}
	}
	return config, m.event(func() error { return nil })
}

func (m *machine) Snapshot(_ context.Context, vm uuid.UUID, key, token secret.Text) (io.ReadCloser, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if vm != m.vm || token.Reveal() != instanceToken || key.Reveal() != m.key {
		m.t.Error("the snapshot is asked for by another one")
	}
	if len(m.answers) > 0 {
		err := m.answers[0]
		m.answers = m.answers[1:]
		return nil, 0, err
	}
	return io.NopCloser(strings.NewReader(m.snapshot)), int64(len(m.snapshot)), m.event(func() error { return nil })
}

func (m *machine) Report(_ context.Context, report openapi.NodeReport, _ secret.Text) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.event(func() error {
		if report.BootstrapKey != m.key {
			m.t.Error("the report has another key")
		}
		m.reports = append(m.reports, report)
		return nil
	})
}

func (m *machine) reported(state openapi.NodeReportState) int {
	n := 0
	for _, report := range m.reports {
		if report.State == state {
			n++
		}
	}
	return n
}

// program is kubeadm, as far as it matters, and systemctl.
func (m *machine) program(ctx context.Context, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var output string
	err := m.event(func() error {
		var err error
		switch line := name + " " + strings.Join(args, " "); {
		case line == "systemctl disable ovks-node.service":
			m.disable++
		case line == "systemctl enable --now ovks-link.service":
			if m.runs > 0 {
				m.t.Error("the service cannot reach the API while kubeadm runs")
			}
			m.links++
		case name == "ctr":
			output, err = m.ctr(line)
		case m.disk != nil && (name == "blkid" || name == "mkfs.ext4" || slices.Contains([]string{"daemon-reload", "enable"}, args[0])):
			output, err = m.useDisk(name, args)
		case line == "kubeadm reset --force --cri-socket unix:///run/containerd/containerd.sock" && m.disk == nil && m.backup == nil,
			line == "kubeadm reset --force --cri-socket unix:///run/containerd/containerd.sock --skip-phases=remove-etcd-member" && (m.disk != nil || m.backup != nil):
			if m.action == openapi.BootstrapActionJoinControlPlane || m.reported(openapi.NodeReportStateSucceeded) > 0 {
				m.t.Error("a node that may be in use was reset")
			}
			m.resets++
			m.used, m.joined = false, false
			err = os.RemoveAll(filepath.Join(m.root, "/etc/kubernetes"))
		case slices.Contains([]string{"init", "join"}, args[0]):
			output, err = m.kubeadm(args)
		default:
			m.t.Errorf("%s was run", line)
		}
		return err
	})
	return output, err
}

// addDisk attaches a disk with the data of a cluster, or an empty one.
func (m *machine) addDisk(data bool) {
	m.t.Helper()
	m.disk = &openapi.DataDisk{ID: uuid.New(), Path: "/var/lib/etcd", MayBeEmpty: !data}
	if m.data = data; data {
		m.onDisk = "DEVNAME=/dev/sdb\nUUID=" + m.disk.ID.String() + "\nTYPE=ext4\nUSAGE=filesystem\n"
	}
	m.put("/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_"+m.disk.ID.String(), "")
}

// addSnapshot has the node start with the data of a backup, on the data disk if there is one.
func (m *machine) addSnapshot() {
	m.snapshot = "all data of the cluster"
	sum := sha256.Sum256([]byte(m.snapshot))
	snapshot := &openapi.DataSnapshot{ID: uuid.New(), SizeBytes: int64(len(m.snapshot)), Sha256: hex.EncodeToString(sum[:])}
	if m.disk == nil {
		m.backup = snapshot
	} else {
		m.disk.Snapshot = snapshot
	}
}

func (m *machine) ctr(line string) (string, error) {
	const etcd = "registry.k8s.io/etcd:3.7.0-0"
	switch line {
	case "ctr -n k8s.io images list -q":
		return "registry.k8s.io/pause:3.10\n" + etcd + "\n", nil
	case "ctr -n k8s.io run --rm --mount type=bind,src=/var/lib/etcd,dst=/data,options=rbind:rw " + etcd + " ovks-restore etcdutl snapshot restore " +
		"/data/ovks-snapshot.db --data-dir /data/ovks-restoring --name prod-1 --initial-cluster prod-1=https://10.0.0.7:2380 " +
		"--initial-advertise-peer-urls https://10.0.0.7:2380 --bump-revision 1000000000 --mark-compacted":
		if m.read("/var/lib/etcd/ovks-snapshot.db") != m.snapshot || m.exists("/var/lib/etcd/member") || m.exists("/var/lib/etcd/ovks-restoring") {
			m.t.Error("this is not what etcdutl needs")
		}
		m.restores++
		m.put("/var/lib/etcd/ovks-restoring/member/snap/db", "restored")
	default:
		m.t.Errorf("%s was run", line)
	}
	return "", nil
}

const mountUnit = unitsPath + "/var-lib-etcd.mount"

func (m *machine) useDisk(name string, args []string) (string, error) {
	id := m.disk.ID.String()
	device := filepath.Join(m.root, "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_"+id)
	switch line := name + " " + strings.Join(args, " "); line {
	case "blkid -p -o export " + device:
		if m.onDisk == "" {
			return "", exec.CommandContext(m.t.Context(), "sh", "-c", "exit 2").Run()
		}
		return m.onDisk, nil
	case "mkfs.ext4 -q -U " + id + " " + device:
		if m.onDisk != "" {
			m.t.Error("the data is gone")
		}
		m.onDisk = "DEVNAME=/dev/sdb\nUUID=" + id + "\nTYPE=ext4\n"
	case "systemctl daemon-reload":
	case "systemctl enable --now var-lib-etcd.mount":
		if !strings.Contains(m.read(mountUnit), "What=/dev/disk/by-uuid/"+id+"\nWhere=/var/lib/etcd\n") || m.onDisk == "" {
			m.t.Errorf("mounted %q by\n%s", m.onDisk, m.read(mountUnit))
		}
		m.put("/var/lib/etcd/lost+found", "")
		if m.data && !m.exists("/var/lib/etcd/member") {
			m.put("/var/lib/etcd/member", "")
		}
	default:
		m.t.Errorf("%s was run", line)
	}
	return "", nil
}

func (m *machine) kubeadm(args []string) (string, error) {
	if m.disk != nil && !m.exists("/var/lib/etcd/lost+found") {
		m.t.Error("kubeadm without the data disk")
	}
	want := "join"
	if m.action == openapi.BootstrapActionInit || m.action == openapi.BootstrapActionRestore {
		want = "init"
	}
	if m.backup != nil {
		m.checkRestored()
	}
	if args[0] != want || args[1] != "--config" || !strings.Contains(m.read(kubeadmPath), joinToken) {
		m.t.Errorf("kubeadm %v", args)
	}
	if m.used {
		m.t.Error("kubeadm on a VM that was used before")
	}
	if m.action != openapi.BootstrapActionJoin && m.read("/etc/kubernetes/pki/ca.key") != "private" {
		m.t.Error("the certificates are not there")
	}
	if !strings.Contains(m.read(hostsPath), "10.0.0.2 api.internal\n") {
		m.t.Error("the name of the API is not there")
	}
	m.runs++
	m.used = true
	if m.kubeadmFails > 0 {
		m.kubeadmFails--
		return "[join] with " + joinToken + "\nerror execution phase preflight", errors.New("kubeadm: exit status 1")
	}
	m.joined = true
	return "", nil
}

func (m *machine) checkDone() {
	m.t.Helper()
	if !m.joined || m.reported(openapi.NodeReportStateSucceeded) == 0 || m.reported(openapi.NodeReportStateFailed) > 0 {
		m.t.Errorf("not joined: %+v", m.reports)
	}
	for _, name := range []string{pointerPath, stateDir + "/state.json", kubeadmPath} {
		if m.exists(name) {
			m.t.Errorf("%s is still there", name)
		}
	}
	api := "10.0.0.2"
	if m.action == openapi.BootstrapActionJoinControlPlane {
		api = "127.0.0.1"
	}
	if want := hostsBegin + "\n" + api + " api.internal\n" + hostsEnd + "\n" + hostsBefore; m.read(hostsPath) != want {
		m.t.Errorf("/etc/hosts:\n%s", m.read(hostsPath))
	}
}

var actions = []openapi.BootstrapAction{
	openapi.BootstrapActionInit, openapi.BootstrapActionJoinControlPlane, openapi.BootstrapActionJoin,
}

func TestJoin(t *testing.T) {
	for _, action := range actions {
		m := newMachine(t, action)
		m.answers = []error{&bootstrap.WaitError{After: 10 * time.Second}, &bootstrap.WaitError{After: 7 * time.Second}}
		if err := m.start(); err != nil {
			t.Fatal(err)
		}
		m.checkDone()
		if m.runs != 1 || m.resets != 0 || m.disable != 1 || !slices.Equal(m.sleeps, []time.Duration{10 * time.Second, 7 * time.Second}) {
			t.Errorf("%s: %d runs, %d resets, disabled %d times, waits %v", action, m.runs, m.resets, m.disable, m.sleeps)
		}
		if action != openapi.BootstrapActionJoin {
			for name, mode := range map[string]fs.FileMode{"ca.key": 0o600, "etcd/ca.crt": 0o644} {
				info, err := os.Stat(filepath.Join(m.root, "/etc/kubernetes/pki", name))
				if err != nil || info.Mode() != mode {
					t.Errorf("%s: %v, %v", name, info, err)
				}
			}
		}
		for _, hidden := range []string{instanceToken, joinToken, m.key, "private"} {
			if strings.Contains(m.logs.String(), hidden) {
				t.Errorf("%q is in the log", hidden)
			}
		}
	}
}

func TestDataDisk(t *testing.T) {
	for _, data := range []bool{false, true} {
		m := newMachine(t, openapi.BootstrapActionInit)
		m.addDisk(data)
		m.kubeadmFails = 1 // the data outlives the reset
		if err := m.start(); err != nil {
			t.Fatal(err)
		}
		m.checkDone()
		info, err := os.Stat(filepath.Join(m.root, "/var/lib/etcd"))
		if err != nil || info.Mode().Perm() != 0o700 || m.resets != 1 || !strings.Contains(m.read(mountUnit), "RequiredBy=kubelet.service") {
			t.Errorf("%v, %v, %d resets, the unit\n%s", err, info, m.resets, m.read(mountUnit))
		}
	}

	for want, spoil := range map[string]func(*machine){
		"should have the data of the cluster and is empty": func(m *machine) { m.onDisk = "" },
		"should have the data of the cluster and has none": func(m *machine) { m.data = false },
		"has something else on it: xfs":                    func(m *machine) { m.onDisk = "TYPE=xfs\nUUID=1\n" },
		"has something else on it: ext4":                   func(m *machine) { m.onDisk = "TYPE=ext4\nUUID=" + uuid.NewString() + "\n" },
		"has something else on it:  gpt":                   func(m *machine) { m.onDisk = "PTTYPE=gpt\n"; m.disk.MayBeEmpty = true },
		"does not see the disk":                            func(m *machine) { m.disk.ID = uuid.New() },
		"wants a disk at":                                  func(m *machine) { m.disk.Path = "/etc/../var" },
	} {
		m := newMachine(t, openapi.BootstrapActionInit)
		m.addDisk(true)
		spoil(m)
		if err := m.start(); !errors.Is(err, ErrFailed) || m.runs != 0 {
			t.Errorf("%s: %v, %d runs of kubeadm", want, err, m.runs)
		}
		if last := m.reports[len(m.reports)-1]; last.State != openapi.NodeReportStateFailed || !strings.Contains(last.Message, want) {
			t.Errorf("no %q in %+v", want, last)
		}
	}
}

func (m *machine) checkRestored() {
	m.t.Helper()
	want := m.backup
	if want == nil {
		want = m.disk.Snapshot
	}
	if m.read("/var/lib/etcd/member/snap/db") != "restored" || strings.TrimSpace(m.read("/var/lib/etcd/ovks-restored")) != want.ID.String() ||
		m.exists("/var/lib/etcd/ovks-snapshot.db") || m.exists("/var/lib/etcd/ovks-restoring") {
		m.t.Error("the data on the disk is not that of the backup, or something is left")
	}
}

func TestSnapshot(t *testing.T) {
	// a new disk, and one with half of a restore
	for _, data := range []bool{false, true} {
		m := newMachine(t, openapi.BootstrapActionInit)
		m.addDisk(data)
		m.disk.MayBeEmpty = false
		m.addSnapshot()
		m.kubeadmFails = 1 // what is restored outlives the reset
		if err := m.start(); err != nil {
			t.Fatal(err)
		}
		m.checkDone()
		m.checkRestored()
		if m.restores != 1 {
			t.Errorf("%d restores: what was written since is lost", m.restores)
		}
	}

	// one of several nodes has the data on its own disk
	m := newMachine(t, openapi.BootstrapActionRestore)
	m.addSnapshot()
	m.kubeadmFails = 1
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	m.checkDone()
	m.checkRestored()
	if m.restores != 1 || m.resets != 1 {
		t.Errorf("%d restores, %d resets", m.restores, m.resets)
	}
	m = newMachine(t, openapi.BootstrapActionRestore)
	if err := m.start(); err == nil || m.runs > 0 {
		t.Errorf("without a backup it makes an empty cluster: %v, %d runs of kubeadm", err, m.runs)
	}

	// it comes damaged for ever: no node, but no wrong data either
	for _, disk := range []bool{true, false} {
		m := newMachine(t, openapi.BootstrapActionRestore)
		if disk {
			m = newMachine(t, openapi.BootstrapActionInit)
			m.addDisk(false)
		}
		m.addSnapshot()
		m.snapshot = "other data of the cluster"[:len(m.snapshot)]
		m.cutAt = 20
		if err := m.start(); err == nil || m.restores > 0 || m.runs > 0 {
			t.Errorf("%v, %d restores, %d runs of kubeadm", err, m.restores, m.runs)
		}
	}
}

// The power goes once, at every moment that something outside of the agent happens.
func TestRebootAnywhere(t *testing.T) {
	for i, action := range append(actions, openapi.BootstrapActionInit, openapi.BootstrapActionInit, openapi.BootstrapActionInit, openapi.BootstrapActionRestore) {
		for _, after := range []bool{false, true} {
			for at := 0; ; at++ {
				m := newMachine(t, action)
				if i >= len(actions) && action == openapi.BootstrapActionInit {
					m.addDisk(i == len(actions)+1)
				}
				restores := i >= len(actions)+2
				if restores {
					m.addSnapshot()
				}
				m.cutAt, m.after = at, after
				first := m.start()
				if m.events <= at {
					if at < 5 {
						t.Fatalf("%s: only %d events", action, at)
					}
					break // the power did not go any more
				}
				if first != nil && m.exists(pointerPath) {
					first = m.start()
				}
				t.Run(fmt.Sprintf("%d-%s-%d-%t", i, action, at, after), func(t *testing.T) {
					m.t = t
					if m.runs == 0 && action != openapi.BootstrapActionJoinControlPlane {
						t.Error("kubeadm never ran")
					}
					if errors.Is(first, ErrFailed) && action == openapi.BootstrapActionJoinControlPlane {
						// kubeadm was at work: another VM has to take its place
						if m.reported(openapi.NodeReportStateFailed) != 1 || !strings.Contains(m.reports[len(m.reports)-1].Message, "restarted") {
							t.Errorf("%+v", m.reports)
						}
						return
					}
					if m.exists(pointerPath) {
						t.Fatalf("not done: %v", first)
					}
					m.checkDone()
					if restores {
						m.checkRestored()
					}
				})
			}
		}
	}
}

func TestKubeadmFails(t *testing.T) {
	for action, want := range map[openapi.BootstrapAction]int{
		openapi.BootstrapActionInit: 3, openapi.BootstrapActionJoin: 3, openapi.BootstrapActionJoinControlPlane: 1,
	} {
		m := newMachine(t, action)
		m.kubeadmFails = 9
		if err := m.start(); !errors.Is(err, ErrFailed) {
			t.Fatalf("%s: %v", action, err)
		}
		last := m.reports[len(m.reports)-1]
		if m.runs != want || m.resets != want-1 || last.State != openapi.NodeReportStateFailed ||
			last.Message != "[join] with ***\nerror execution phase preflight\nkubeadm: exit status 1" {
			t.Errorf("%s: %d runs, %d resets, %+v", action, m.runs, m.resets, last)
		}
		// a reboot does not change it
		if err := m.start(); !errors.Is(err, ErrFailed) || m.runs != want || m.reported(openapi.NodeReportStateFailed) != 1 {
			t.Errorf("%s, once more: %v, %d runs", action, err, m.runs)
		}
	}

	m := newMachine(t, openapi.BootstrapActionJoin)
	m.kubeadmFails = 2
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	m.checkDone()
	if !slices.Equal(m.sleeps, []time.Duration{attemptPause, 2 * attemptPause}) {
		t.Errorf("waits %v", m.sleeps)
	}
}

func TestServiceIsDown(t *testing.T) {
	m := newMachine(t, openapi.BootstrapActionJoin)
	for range 9 {
		m.answers = append(m.answers, &bootstrap.UnavailableError{What: "the engine", Err: errors.New("down")})
	}
	m.answers = append(m.answers, &bootstrap.TooManyError{After: 2 * time.Minute})
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	m.checkDone()
	if len(m.sleeps) != 10 || m.sleeps[0] < time.Second || m.sleeps[0] > 2*time.Second || m.sleeps[8] < maxPause/2 ||
		m.sleeps[8] > maxPause || m.sleeps[9] != 2*time.Minute {
		t.Errorf("waits %v", m.sleeps)
	}
}

func TestRefused(t *testing.T) {
	for _, refusal := range []error{bootstrap.ErrUnauthorized, &bootstrap.ForbiddenError{Reason: "The instance is not starting"}} {
		m := newMachine(t, openapi.BootstrapActionJoin)
		m.answers = []error{refusal}
		if err := m.start(); !errors.Is(err, ErrFailed) || m.runs > 0 || len(m.sleeps) > 0 || !m.exists(pointerPath) {
			t.Errorf("%v: %v, %d runs", refusal, err, m.runs)
		}
	}
}

// Whoever answers in the place of the service gets no token.
func TestOnlyTheService(t *testing.T) {
	var asked []string
	stranger := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer stranger.Close()
	stranger.Config.ErrorLog = logging.Standard(logging.Discard())
	stop := func(m *machine) error {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		agent := &Agent{Root: m.root, Logger: logging.Discard(), Run: m.program, Sleep: func(context.Context, time.Duration) bool {
			cancel()
			return false
		}}
		return agent.Join(ctx)
	}

	m := newMachine(t, openapi.BootstrapActionJoin)
	m.point(stranger.URL)
	if err := stop(m); !errors.Is(err, context.Canceled) || !slices.Equal(asked, []string{"/node/v1/bootstrap"}) {
		t.Errorf("a redirect: %v, asked for %v", err, asked)
	}

	asked = nil
	m = newMachine(t, openapi.BootstrapActionJoin)
	m.point(strings.Replace(stranger.URL, "127.0.0.1", "localhost", 1)) // its certificate is for another name
	if err := stop(m); err == nil || len(asked) > 0 {
		t.Errorf("another name: %v, asked for %v", err, asked)
	}
	m.point(stranger.URL)
	m.put(caPath, foreignCA(t))
	if err := stop(m); err == nil || !strings.Contains(err.Error(), "unknown authority") || len(asked) > 0 {
		t.Errorf("another authority: %v, asked for %v", err, asked)
	}
	for _, address := range []string{"http://engine.example.com/api", "engine.example.com", "https://", ""} {
		m.point(address)
		if err := m.start(); err == nil || errors.Is(err, ErrFailed) || strings.Contains(err.Error(), instanceToken) {
			t.Errorf("%q: %v", address, err)
		}
	}
	m.put(pointerPath, `{"instance_token": "`+instanceToken+`", oops`)
	if err := m.start(); err == nil || strings.Contains(err.Error(), instanceToken) {
		t.Errorf("a broken pointer: %v", err)
	}
}

// No DNS server knows the name of the service: the VM is told the address.
func TestLink(t *testing.T) {
	for _, action := range []openapi.BootstrapAction{openapi.BootstrapActionInit, openapi.BootstrapActionJoinControlPlane, openapi.BootstrapActionJoin} {
		m := newMachine(t, action)
		var pointer map[string]string
		if err := json.Unmarshal([]byte(m.read(pointerPath)), &pointer); err != nil {
			t.Fatal(err)
		}
		server, err := url.Parse(pointer["server"])
		if err != nil {
			t.Fatal(err)
		}
		// the name in the certificate of the test server, where nothing listens
		m.pointTo("https://example.com:1/api", server.Host)
		if err := m.start(); err != nil {
			t.Fatal(err)
		}
		if action == openapi.BootstrapActionJoin {
			if m.links != 0 || m.exists(linkPath) {
				t.Error("a worker has no API to lead to")
			}
			continue
		}
		want := `{"address":"` + server.Host + `","name":"example.com","cluster_id":"` + clusterID.String() + `","node":"prod-1"}`
		if got := m.read(linkPath); m.links != 1 || got != want {
			t.Errorf("%s: %d starts with %s", action, m.links, got)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		agent := &Agent{Root: m.root, Logger: logging.Discard()}
		if err := agent.Link(ctx); err != nil {
			t.Error(err)
		}
		m.put(linkPath, `{"address": "10.0.0.250:9443"}`)
		if err := agent.Link(ctx); err == nil {
			t.Error("it connects as nobody")
		}
	}
}

func TestOneAgent(t *testing.T) {
	m := newMachine(t, openapi.BootstrapActionJoin)
	unlock, err := (&Agent{Root: m.root}).lock()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.start(); err == nil || !strings.Contains(err.Error(), "another ovks-node") {
		t.Errorf("a second agent: %v", err)
	}
	unlock()
	if err := m.start(); err != nil {
		t.Error(err)
	}
}

func TestHosts(t *testing.T) {
	entries := []openapi.HostsEntry{{IP: "10.0.0.2", Names: []string{"a", "b"}}}
	const block = hostsBegin + "\n10.0.0.2 a b\n" + hostsEnd + "\n"
	for before, want := range map[string]string{
		"":                      block,
		"127.0.0.1 localhost\n": block + "127.0.0.1 localhost\n",
		"127.0.0.1 localhost":   block + "127.0.0.1 localhost",
		"x\n" + hostsBegin + "\n1.1.1.1 a\n" + hostsEnd + "\ny\n": block + "x\ny\n",
	} {
		if got := withHosts(before, entries); got != want {
			t.Errorf("%q becomes %q", before, got)
		}
		if got := withHosts(want, entries); got != want {
			t.Errorf("twice: %q", got)
		}
	}

	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte(withHosts("x\n", append(entries, entries...))), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	if err := setHosts(path, entries); err != nil { // shorter than before
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if text, err := os.ReadFile(path); err != nil || string(text) != block+"x\n" || !os.SameFile(before, after) {
		t.Errorf("%v, %q", err, text)
	}
}

func TestRunner(t *testing.T) {
	var shown bytes.Buffer
	output, err := runner(&shown)(t.Context(), "sh", "-c", "echo one "+joinToken+"; printf two >&2; exit 3")
	if err == nil || err.Error() != "sh: exit status 3" || output != "one "+joinToken+"\ntwo\n" {
		t.Errorf("%v, %q", err, output)
	}
	if shown.String() != "one ***\ntwo\n" {
		t.Errorf("shown: %q", shown.String())
	}
	if text := tail(strings.Repeat("я", maxMessage)); len(text) > maxMessage+3 || !strings.HasSuffix(text, "я") {
		t.Errorf("%d bytes", len(text))
	}
}

type kept struct{}

func (kept) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	return secret.Text{}, store.ErrNotFound
}

func (kept) AddClusterSecret(_ context.Context, _ uuid.UUID, _ string, value secret.Text) (secret.Text, error) {
	return value, nil
}

func foreignCA(t *testing.T) string {
	t.Helper()
	authorities, err := pki.Ensure(t.Context(), kept{}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	return authorities.CACertificate()
}
