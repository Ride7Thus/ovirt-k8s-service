// Package node makes a VM a node of its cluster: it asks the service what to do, runs kubeadm and
// tells how it went. A reboot at any moment is no harm: the next start goes on.
package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	utilnet "k8s.io/apimachinery/pkg/util/net"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/redact"
)

const (
	pointerPath = "/etc/ovirt-k8s-service/node.json"
	caPath      = "/etc/pki/ovirt-k8s-service/ca.pem"
	hostsPath   = "/etc/hosts"
	linkPath    = "/etc/ovirt-k8s-service/link.json"
	keyPath     = "/etc/kubernetes/pki/sa.key"
	stateDir    = "/var/lib/ovirt-k8s-service"
	// the configuration of kubeadm has a token: it is in memory only
	kubeadmPath = "/run/ovirt-k8s-service/kubeadm.yaml"

	criSocket = "unix:///run/containerd/containerd.sock"
	unit      = "ovks-node.service"
	linkUnit  = "ovks-link.service"

	// keepData skips the phase of `kubeadm reset` that deletes the data of etcd too
	keepData = "--skip-phases=remove-etcd-member"

	// kubeadm has timeouts of its own, of some minutes each
	kubeadmTimeout = 20 * time.Minute
	attempts       = 3
	attemptPause   = 30 * time.Second
	// maxMessage is below the limit of the contract
	maxMessage = 3500
)

// ErrFailed tells that this VM does not become a node: another one has to take its place.
var ErrFailed = errors.New("the node could not join")

// Runner runs a program and returns what it printed.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// Agent does the work.
type Agent struct {
	// Root is "" except in tests
	Root   string
	Run    Runner
	Logger *logrus.Logger
	// Sleep waits; false when the context is over
	Sleep func(context.Context, time.Duration) bool
	// Address is the one kubeadm gives the etcd of this VM
	Address func() (net.IP, error)
}

// New makes the agent of this VM. The output of the programs goes to w too, without secrets.
func New(logger *logrus.Logger, w io.Writer) *Agent {
	return &Agent{Run: runner(w), Logger: logger, Sleep: sleep, Address: utilnet.ChooseHostInterface}
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (a *Agent) path(name string) string { return filepath.Join(a.Root, name) }

// Join makes the VM a node. It returns nil when that is done, ErrFailed when it will never be, and
// another error when the next start may go on.
func (a *Agent) Join(ctx context.Context) error {
	var who pointer
	if err := readJSON(a.path(pointerPath), &who); err != nil {
		return err
	}
	if who.VMID == uuid.Nil || who.InstanceToken == "" {
		return errors.New(a.path(pointerPath) + " has no vm_id or instance_token")
	}
	base, err := checkServer(who.Server)
	if err != nil {
		return err
	}
	unlock, err := a.lock()
	if err != nil {
		return err
	}
	defer unlock()
	web, err := newHTTP(a.path(caPath), who.Address)
	if err != nil {
		return err
	}
	defer web.CloseIdleConnections()
	s, err := a.load()
	if err != nil {
		return err
	}
	j := &joining{Agent: a, who: who, state: s, server: &server{
		base: base, token: who.InstanceToken, http: web, sleep: a.Sleep,
		log: func(message string, err error) { a.Logger.WithError(err).Warn(message) },
	}}
	return j.run(ctx)
}

// lock keeps a second agent out, which would reset what the first one does.
func (a *Agent) lock() (func(), error) {
	path := filepath.Join(a.path(stateDir), "lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- a file of this program
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // #nosec G115 -- a descriptor
		_ = file.Close()
		return nil, errors.New("another ovks-node is running")
	}
	return func() { _ = file.Close() }, nil
}

type joining struct {
	*Agent
	who    pointer
	state  *state
	server *server
}

func (j *joining) run(ctx context.Context) error {
	for !j.state.Joined && j.state.Failed == nil {
		if err := j.attempt(ctx); err != nil {
			return err
		}
	}
	if j.state.Failed != nil {
		return j.giveUp(ctx)
	}
	if len(j.state.HostsAfter) > 0 {
		if err := setHosts(j.path(hostsPath), j.state.HostsAfter); err != nil {
			return err
		}
	}
	if err := j.report(ctx, openapi.NodeReportStateSucceeded, "joined", ""); err != nil {
		return err
	}
	j.Logger.Info("this VM is a node now")
	return j.cleanUp(ctx)
}

// attempt runs kubeadm once. What comes of it is in the state: Joined, Failed, or neither to try
// once more. An error is for the next start.
func (j *joining) attempt(ctx context.Context) error {
	s := j.state
	if s.Attempts > 0 {
		last := s.LastError
		if last == "" {
			last = "the VM was restarted while kubeadm was at work"
		}
		// it may be a member of etcd, which a second one would not replace
		if s.Action == openapi.BootstrapActionJoinControlPlane || s.Attempts >= attempts {
			return j.fail("kubeadm", last)
		}
		j.Logger.WithField("attempt", s.Attempts).Warn("kubeadm runs again: " + last)
		j.progress(ctx, fmt.Sprintf("attempt %d of %d: %s", s.Attempts, attempts, last))
	}

	var config openapi.BootstrapConfig
	err := j.server.post(ctx, "/node/v1/bootstrap", openapi.BootstrapRequest{VMID: j.who.VMID, BootstrapKey: s.Key}, &config)
	if err != nil {
		return refused(err)
	}
	var command string
	switch config.Action {
	case openapi.BootstrapActionInit:
		command = "init"
	case openapi.BootstrapActionRestore:
		if config.Snapshot == nil {
			return errors.New("the service wants a backup to be restored and names none")
		}
		command = "init"
	case openapi.BootstrapActionJoin, openapi.BootstrapActionJoinControlPlane:
		command = "join"
	default:
		return fmt.Errorf("the service wants %q, which this version of ovks-node does not know", config.Action)
	}
	j.Logger.WithFields(logrus.Fields{"action": config.Action, "node": config.NodeName}).Info("got the configuration")
	reset := []string{"reset", "--force", "--cri-socket", criSocket}
	if disk := config.DataDisk; disk != nil {
		if err := j.mount(ctx, *disk, config.NodeName); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			// another VM may do better; the data stays as it is
			return j.fail("data disk", err.Error())
		}
		reset = append(reset, keepData)
	}
	if config.Action == openapi.BootstrapActionRestore {
		if err := j.restoreHere(ctx, *config.Snapshot, config.NodeName); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return j.fail("backup", err.Error())
		}
		reset = append(reset, keepData)
	}
	again := s.Attempts > 0
	if again {
		if err := j.count(config.Action); err != nil {
			return err
		}
		if output, err := j.kubeadm(ctx, reset...); err != nil {
			return j.ended(ctx, err, output)
		}
	}
	if err := j.write(config); err != nil {
		return err
	}
	defer func() { _ = os.Remove(j.path(kubeadmPath)) }()
	if config.Action != openapi.BootstrapActionJoin {
		if err := j.startLink(ctx, config); err != nil {
			return err
		}
	}
	j.progress(ctx, "")

	if !again { // as late as possible: from here on a control plane node cannot try again
		if err := j.count(config.Action); err != nil {
			return err
		}
	}
	args := []string{command, "--config", j.path(kubeadmPath)}
	if command == "init" {
		args = append(args, "--skip-token-print")
	}
	if output, err := j.kubeadm(ctx, args...); err != nil {
		return j.ended(ctx, err, output)
	}
	s.Joined, s.HostsAfter = true, config.HostsAfter
	return j.save(s)
}

// count stores that kubeadm is about to change this VM.
func (j *joining) count(action openapi.BootstrapAction) error {
	j.state.Action, j.state.LastError = action, ""
	j.state.Attempts++
	return j.save(j.state)
}

func (j *joining) kubeadm(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, kubeadmTimeout)
	defer cancel()
	return j.Run(ctx, "kubeadm", args...)
}

// ended stores why kubeadm ended without success. When the VM shuts down it is not its fault.
func (j *joining) ended(ctx context.Context, err error, output string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	j.state.LastError = tail(redact.Text(strings.TrimSpace(output)) + "\n" + err.Error())
	if err := j.save(j.state); err != nil {
		return err
	}
	if j.state.Action != openapi.BootstrapActionJoinControlPlane && j.state.Attempts < attempts &&
		!j.Sleep(ctx, attemptPause*time.Duration(j.state.Attempts)) {
		return context.Cause(ctx)
	}
	return nil
}

// tail is the end of a text: there kubeadm tells the reason.
func tail(text string) string {
	if len(text) > maxMessage {
		text = "…" + text[len(text)-maxMessage:]
	}
	return strings.ToValidUTF8(text, "")
}

func (j *joining) write(config openapi.BootstrapConfig) error {
	for _, file := range config.Files {
		mode, err := strconv.ParseUint(file.Mode, 8, 9)
		if err != nil || !filepath.IsAbs(file.Path) {
			return fmt.Errorf("the service wants a file %q with the mode %q", file.Path, file.Mode)
		}
		if err := writeFile(j.path(file.Path), []byte(file.Content), fs.FileMode(mode)); err != nil {
			return err
		}
	}
	if err := setHosts(j.path(hostsPath), config.Hosts); err != nil {
		return err
	}
	return writeFile(j.path(kubeadmPath), []byte(config.KubeadmConfig), 0o600)
}

func (j *joining) fail(step, message string) error {
	j.state.Failed = &failure{Step: step, Message: message}
	return j.save(j.state)
}

func (j *joining) giveUp(ctx context.Context) error {
	failed := j.state.Failed
	if !j.state.Reported {
		if err := j.report(ctx, openapi.NodeReportStateFailed, failed.Step, failed.Message); err != nil {
			return err
		}
		j.state.Reported = true
		if err := j.save(j.state); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: %s: %s", ErrFailed, failed.Step, failed.Message)
}

func (j *joining) message(state openapi.NodeReportState, step, message string) openapi.NodeReport {
	return openapi.NodeReport{VMID: j.who.VMID, BootstrapKey: j.state.Key, State: state, Step: step, Message: message}
}

// report tells the service until it knows.
func (j *joining) report(ctx context.Context, state openapi.NodeReportState, step, message string) error {
	return refused(j.server.post(ctx, "/node/v1/report", j.message(state, step, message), nil))
}

// progress tells the service once: it is only for people who look on.
func (j *joining) progress(ctx context.Context, message string) {
	once := *j.server
	once.sleep = func(context.Context, time.Duration) bool { return false }
	once.log = func(string, error) {}
	if err := once.post(ctx, "/node/v1/report", j.message(openapi.NodeReportStateRunning, "kubeadm", message), nil); err != nil {
		j.Logger.WithError(err).Debug("the progress was not reported")
	}
}

func refused(err error) error {
	var final *refusal
	if errors.As(err, &final) {
		return fmt.Errorf("%w: %w", ErrFailed, err)
	}
	return err
}

// cleanUp takes away the secrets and does not start the agent again. The pointer goes first:
// without it nothing asks with a new key.
func (j *joining) cleanUp(ctx context.Context) error {
	if err := os.Remove(j.path(pointerPath)); err != nil {
		return err
	}
	if err := errors.Join(syncDirectory(filepath.Dir(j.path(pointerPath))), os.Remove(j.statePath())); err != nil {
		return err
	}
	if output, err := j.Run(ctx, "systemctl", "disable", unit); err != nil {
		j.Logger.WithError(err).Warn("the unit stays enabled, but it does nothing any more: " + strings.TrimSpace(output))
	}
	return nil
}
