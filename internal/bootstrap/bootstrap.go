// Package bootstrap tells the VMs of the clusters how to become nodes. A VM only says which one it
// is and proves it; its cluster, its role and when it is its turn are decided here.
package bootstrap

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/redact"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// waitFor is after how long a node asks again when it is not its turn.
const waitFor = 10 * time.Second

// ErrUnauthorized tells that the token is not the one of an instance.
var ErrUnauthorized = errors.New("the instance token is not valid")

// ForbiddenError tells that the VM gets nothing. The node reads the text.
type ForbiddenError struct{ Reason string }

func (e *ForbiddenError) Error() string { return e.Reason }

// WaitError tells that it is not the turn of the node yet.
type WaitError struct{ After time.Duration }

func (e *WaitError) Error() string { return "not the turn of this node yet" }

// TooManyError tells that the requests come too fast.
type TooManyError struct{ After time.Duration }

func (e *TooManyError) Error() string { return "too many requests" }

// UnavailableError tells that something the answer needs does not work now.
type UnavailableError struct {
	What string
	Err  error
}

func (e *UnavailableError) Error() string { return e.What + ": " + e.Err.Error() }

func (e *UnavailableError) Unwrap() error { return e.Err }

// Issuer makes the token of a joining node valid; kube.Issue does.
type Issuer func(ctx context.Context, endpoint string, authorities *pki.Bundle, token kube.BootstrapToken, node string) error

// Service answers the nodes.
type Service struct {
	Store       *store.Store
	Autoscaling *autoscaling.Client
	Engine      *engine.Client
	Issue       Issuer
	// Backups has the data of the backups; *backups.Service does
	Backups interface {
		Open(row *store.Backup) (io.ReadCloser, error)
	}
	Logger *logrus.Logger

	limits *limits
}

// New makes the service.
func New(database *store.Store, groups *autoscaling.Client, machines *engine.Client, logger *logrus.Logger) *Service {
	return &Service{
		Store: database, Autoscaling: groups, Engine: machines, Issue: kube.Issue, Logger: logger, limits: newLimits(),
	}
}

// Bootstrap returns what a VM has to do to join its cluster. The first key of a VM is the only
// one that gets an answer.
func (s *Service) Bootstrap(ctx context.Context, vm uuid.UUID, key, token secret.Text) (*openapi.BootstrapConfig, error) {
	instance, err := s.identify(ctx, vm, token)
	if err != nil {
		return nil, err
	}
	state := autoscaling.InstanceLifecycleState("")
	if instance.LifecycleState != nil {
		state = *instance.LifecycleState
	}
	if state != autoscaling.InstanceLifecycleStatePending && state != autoscaling.InstanceLifecycleStatePendingWait ||
		instance.TerminationRequested != nil {
		return nil, &ForbiddenError{"The instance is not starting"}
	}
	if instance.AutoscalingGroupID == nil {
		return nil, &ForbiddenError{"The instance is in no group"}
	}
	cluster, nodeGroup, err := s.Store.GroupOwner(ctx, *instance.AutoscalingGroupID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &ForbiddenError{"The group of the instance belongs to no cluster"}
	}
	if err != nil {
		return nil, err
	}
	machine, err := s.Engine.VM(ctx, vm.String())
	if err != nil {
		return nil, &UnavailableError{"the engine", err}
	}
	p := plan{
		cluster: cluster, nodeGroup: nodeGroup, name: strings.ToLower(machine.Name), providerID: kube.ProviderID(vm),
		token: kube.NewBootstrapToken(vm, key),
	}
	if faults := validation.IsDNS1123Subdomain(p.name); len(faults) > 0 {
		return nil, fmt.Errorf("the name of the VM %s cannot be the one of a node: %s", vm, faults[0])
	}
	claim := store.NodeClaim{
		VMID: vm, ClusterID: cluster.ID, Name: p.name, LifecycleState: string(state), KeyHash: hash(key),
	}
	if nodeGroup != nil {
		claim.NodeGroupID = &nodeGroup.ID
	}
	if p.action, err = s.claim(ctx, claim); err != nil {
		return nil, err
	}

	if p.action == openapi.BootstrapActionInit {
		if p.disk, err = s.dataDisk(ctx, cluster, vm); err != nil {
			return nil, err
		}
		if p.disk == nil && cluster.RestoreID != nil {
			// an action of its own: an older agent would not see the snapshot and make an empty cluster
			p.action = openapi.BootstrapActionRestore
			if p.snapshot, err = s.snapshotOf(ctx, cluster); err != nil {
				return nil, err
			}
		}
	}
	if p.bundle, err = pki.Load(ctx, s.Store, cluster.ID); err != nil {
		return nil, fmt.Errorf("the certificate authorities of the cluster %s: %w", cluster.ID, err)
	}
	config, err := p.config()
	if err != nil {
		return nil, err
	}
	if p.action == openapi.BootstrapActionJoin || p.action == openapi.BootstrapActionJoinControlPlane {
		if err := s.Issue(ctx, *cluster.Endpoint, p.bundle, p.token, p.name); err != nil {
			return nil, &UnavailableError{"the API of the cluster", err}
		}
	}
	s.Logger.WithFields(logrus.Fields{"cluster": cluster.ID, "node": p.name, "action": p.action}).Info("a node got its configuration")
	return config, nil
}

// claim asks for the turn of a node. The init role moves to it when the VM that had it is gone.
func (s *Service) claim(ctx context.Context, claim store.NodeClaim) (openapi.BootstrapAction, error) {
	turn, err := s.Store.ClaimNode(ctx, claim)
	if err == nil && turn.InitVM != nil {
		gone, checkErr := s.gone(ctx, *turn.InitVM)
		if checkErr != nil {
			return "", checkErr
		}
		if gone {
			if err := s.Store.ReleaseInit(ctx, claim.ClusterID, *turn.InitVM); err != nil {
				return "", err
			}
			turn, err = s.Store.ClaimNode(ctx, claim)
		}
	}
	switch {
	case errors.Is(err, store.ErrNodeRejected), errors.Is(err, store.ErrNodeReady), errors.Is(err, store.ErrClusterClosed):
		s.Logger.WithError(err).WithFields(logrus.Fields{"cluster": claim.ClusterID, "vm": claim.VMID}).Warn("a node was refused")
		return "", &ForbiddenError{"The node gets no configuration: " + err.Error()}
	case err != nil:
		return "", err
	case turn.Action == "":
		return "", &WaitError{waitFor}
	}
	return turn.Action, nil
}

// gone asks the engine: ovirt-autoscaling also forgets a VM that is detached and still runs.
func (s *Service) gone(ctx context.Context, vm uuid.UUID) (bool, error) {
	_, err := s.Engine.VM(ctx, vm.String())
	if err != nil && !clients.IsNotFound(err) {
		return false, &UnavailableError{"the engine", err}
	}
	return err != nil, nil
}

// identify checks that the token is the one of the instance itself and returns the instance.
func (s *Service) identify(ctx context.Context, vm uuid.UUID, token secret.Text) (*autoscaling.Instance, error) {
	if !token.IsSet() {
		return nil, ErrUnauthorized
	}
	if after := s.limits.wait(vm, token); after > 0 {
		return nil, &TooManyError{after}
	}
	metadata, err := s.Autoscaling.InstanceMetadata(ctx, vm, token)
	var refusal *clients.Error
	if errors.As(err, &refusal) && !refusal.Foreign {
		switch refusal.Status {
		case http.StatusUnauthorized:
			return nil, ErrUnauthorized
		case http.StatusForbidden:
			return nil, &ForbiddenError{"The token is not the one of this instance"}
		case http.StatusNotFound:
			return nil, &ForbiddenError{"The VM is no instance of a group"}
		}
	}
	if err != nil {
		return nil, &UnavailableError{"ovirt-autoscaling", err}
	}
	// a user of the engine may read the metadata too, with a token of its own
	own := metadata.Lifecycle.InstanceToken
	if own == nil || *own == "" || subtle.ConstantTimeCompare([]byte(*own), []byte(token.Reveal())) != 1 {
		return nil, ErrUnauthorized
	}
	instance, err := s.Autoscaling.Instance(ctx, vm)
	if clients.IsNotFound(err) {
		return nil, &ForbiddenError{"The VM is no instance of a group"}
	}
	if err != nil {
		return nil, &UnavailableError{"ovirt-autoscaling", err}
	}
	return &instance, nil
}

// Report stores how far a node is.
func (s *Service) Report(ctx context.Context, report openapi.NodeReport, token secret.Text) error {
	if _, err := s.identify(ctx, report.VMID, token); err != nil {
		return err
	}
	text := report.Step
	if message := strings.TrimSpace(report.Message); message != "" {
		text += ": " + message
	}
	err := s.Store.ReportNode(ctx, store.NodeReport{
		VMID: report.VMID, KeyHash: hash(secret.New(report.BootstrapKey)), State: report.State, Message: redact.Text(text),
	})
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNodeRejected) {
		return &ForbiddenError{"The report is not of a node of this service, or not with its key"}
	}
	return err
}

func hash(key secret.Text) []byte {
	sum := sha256.Sum256([]byte(key.Reveal()))
	return sum[:]
}
