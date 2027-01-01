// Package volumes makes the persistent volumes of the clusters: disks of the engine. Their CSI
// driver asks for them, and never gets an account of the engine.
//
// Nothing goes on in the background. Every call takes one step and tells how far it is; the driver
// repeats it. The id of a disk is known before the engine is asked, so no call makes a second one.
package volumes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

const (
	mib = 1 << 20
	// settle is how long a disk may still appear whose creation got no answer: an engine with too much to
	// do was seen to make one after two minutes
	settle = 5 * time.Minute
	// asked is how old the last trace of a request may be for a volume that is being made
	asked = 5 * time.Minute
	// abandoned is after how long without a request nobody waits for a new volume any more
	abandoned = time.Hour
	// sweepAtOnce is how many volumes one pass deletes at most
	sweepAtOnce = 10
)

var (
	// ErrNotFound tells that the cluster has no such volume.
	ErrNotFound = errors.New("there is no such volume")
	// ErrNoNode tells that the cluster has no such node.
	ErrNoNode = errors.New("the cluster has no such node")
)

// ConflictError tells why something cannot be done now. The users of the cluster read it.
type ConflictError struct{ Reason string }

func (e *ConflictError) Error() string { return e.Reason }

// NoSpaceError tells that the storage domain is full.
type NoSpaceError struct{ Reason string }

func (e *NoSpaceError) Error() string { return e.Reason }

// Service makes the volumes.
type Service struct {
	Store  *store.Store
	Engine *engine.Client
	// Domains are the names of the storage domains volumes may be in; none: no volumes are made, but
	// the ones that are there can still be used and deleted
	Domains []string

	now    func() time.Time
	settle time.Duration
}

// New makes the service.
func New(database *store.Store, machines *engine.Client, domains []string) *Service {
	return &Service{Store: database, Engine: machines, Domains: domains, now: time.Now, settle: settle}
}

// StorageDomains returns the names of the storage domains volumes may be in.
func (s *Service) StorageDomains() []string { return append([]string{}, s.Domains...) }

// Create returns the volume with the name of the request, and starts to make it if there is none.
// What is wrong with the request is told as validation.Errors.
func (s *Service) Create(ctx context.Context, cluster uuid.UUID, request *openapi.VolumeCreate) (*openapi.Volume, error) {
	v, err := s.Store.VolumeNamed(ctx, cluster, request.Name)
	if errors.Is(err, store.ErrNotFound) {
		v, err = s.add(ctx, cluster, request)
		if errors.Is(err, store.ErrExists) {
			v, err = s.Store.VolumeNamed(ctx, cluster, request.Name)
		}
	}
	if err != nil {
		return nil, err
	}
	if v.State == store.VolumeDeleting {
		return nil, &ConflictError{"The volume with this name is being deleted"}
	}
	return s.look(ctx, v)
}

// Get returns a volume, or ErrNotFound.
func (s *Service) Get(ctx context.Context, cluster uuid.UUID, id string) (*openapi.Volume, error) {
	v, err := s.volume(ctx, cluster, id)
	if err != nil {
		return nil, err
	}
	return s.look(ctx, v)
}

// volume returns a volume nobody has asked to delete.
func (s *Service) volume(ctx context.Context, cluster uuid.UUID, id string) (*store.Volume, error) {
	v, err := s.find(ctx, cluster, id)
	if err == nil && v.State == store.VolumeDeleting {
		return nil, ErrNotFound
	}
	return v, err
}

func (s *Service) find(ctx context.Context, cluster uuid.UUID, id string) (*store.Volume, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, ErrNotFound
	}
	v, err := s.Store.Volume(ctx, cluster, parsed)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	return v, err
}

// add stores a new volume and where its disk goes.
func (s *Service) add(ctx context.Context, id uuid.UUID, request *openapi.VolumeCreate) (*store.Volume, error) {
	wanted, err := readParameters(request.Parameters)
	if err != nil {
		return nil, err
	}
	if len(s.Domains) == 0 {
		return nil, &ConflictError{"No storage domain is allowed for volumes: [VOLUMES] storage-domains is not set"}
	}
	if wanted.domain != "" && !slices.Contains(s.Domains, wanted.domain) {
		return nil, invalid(storageDomainName, "is not one of the storage domains for volumes")
	}
	cluster, err := s.Store.Cluster(ctx, id)
	if err != nil {
		return nil, err
	}
	place, err := s.place(ctx, cluster, wanted)
	if err != nil {
		return nil, err
	}
	place.ClusterID, place.Name, place.SizeBytes = id, request.Name, roundUp(request.SizeBytes)
	err = s.Store.AddVolume(ctx, place)
	if errors.Is(err, store.ErrClusterClosed) {
		return nil, &ConflictError{"The cluster is being deleted"}
	}
	return place, err
}

// place chooses the storage domain with the most space, and the format for it.
func (s *Service) place(ctx context.Context, cluster *store.Cluster, wanted parameters) (*store.Volume, error) {
	// a VM can only have disks of its own data center, and that is the one of its networks
	network, err := s.Engine.VnicProfile(ctx, cluster.VnicProfileID.String())
	if err != nil {
		return nil, err
	}
	domains, err := s.Engine.StorageDomains(ctx)
	if err != nil {
		return nil, err
	}
	profiles := map[string]uuid.UUID{}
	if wanted.profile != "" {
		all, err := s.Engine.DiskProfiles(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range all {
			if p.Name != wanted.profile {
				continue
			}
			if profiles[p.StorageDomain.ID], err = uuid.Parse(p.ID); err != nil {
				return nil, fmt.Errorf("the id of the disk profile %s: %w", p.Name, err)
			}
		}
	}
	domains = slices.DeleteFunc(domains, func(d engine.StorageDomain) bool {
		_, profiled := profiles[d.ID]
		return !slices.Contains(s.Domains, d.Name) || !d.In(network.DataCenterID) ||
			wanted.domain != "" && d.Name != wanted.domain || wanted.profile != "" && !profiled
	})
	if len(domains) == 0 {
		if wanted.profile != "" {
			return nil, invalid(diskProfileName, "no storage domain for volumes in the data center of the cluster has this disk profile")
		}
		return nil, &ConflictError{"The data center of the cluster has no such storage domain"}
	}
	best := slices.MaxFunc(domains, func(a, b engine.StorageDomain) int { return cmp.Compare(a.Available, b.Available) })
	v := &store.Volume{Format: "raw", Sparse: wanted.thin}
	switch best.Storage.Type {
	case "nfs", "localfs", "posixfs", "glusterfs":
	case "iscsi", "fcp":
		if wanted.thin {
			// a block device has no holes
			v.Format = "cow"
		}
	default:
		return nil, &ConflictError{fmt.Sprintf("Volumes cannot be in the storage domain %s of the type %s", best.Name, best.Storage.Type)}
	}
	if v.StorageDomainID, err = uuid.Parse(best.ID); err != nil {
		return nil, fmt.Errorf("the id of the storage domain %s: %w", best.Name, err)
	}
	if id, ok := profiles[best.ID]; ok {
		v.DiskProfileID = &id
	}
	return v, nil
}

func roundUp(size int64) int64 { return max(1, (size+mib-1)/mib) * mib }

// look tells how a volume is, and goes on with one that is being made.
func (s *Service) look(ctx context.Context, v *store.Volume) (*openapi.Volume, error) {
	if v.State == store.VolumeCreating && s.now().Sub(v.UpdatedAt) > asked {
		// for Sweep
		if err := s.Store.TouchVolume(ctx, v, s.now()); err != nil {
			return nil, changed(err)
		}
	}
	disk, err := s.Engine.Disk(ctx, v.ID.String())
	switch {
	case clients.IsNotFound(err) && v.State == store.VolumeReady:
		return told(v, 0, openapi.VolumeStatusFailed, "The disk of the volume was deleted in the engine"), nil
	case clients.IsNotFound(err) && v.Made:
		// the engine deletes a disk it could not finish; the next request with the name starts anew
		return told(v, 0, openapi.VolumeStatusFailed, "The engine could not make the disk, its events tell why"), s.Store.ForgetVolume(ctx, v)
	case clients.IsNotFound(err):
		return s.make(ctx, v)
	case err != nil:
		return nil, err
	}
	switch disk.Status {
	case engine.DiskOK:
		if v.State == store.VolumeCreating {
			if err := s.Store.SetVolumeReady(ctx, v); err != nil {
				return nil, err
			}
		}
		return told(v, disk.Size, openapi.VolumeStatusReady, ""), nil
	case engine.DiskLocked:
		if v.State == store.VolumeReady {
			return told(v, disk.Size, openapi.VolumeStatusExpanding, ""), nil
		}
		if !v.Made {
			err = s.Store.SetVolumeMade(ctx, v)
		}
		return told(v, disk.Size, openapi.VolumeStatusCreating, ""), changed(err)
	}
	if v.State == store.VolumeCreating {
		// it holds no data
		if err := s.Engine.DeleteDisk(ctx, v.ID.String()); err != nil && !clients.IsRefused(err) {
			return nil, err
		}
	}
	return told(v, disk.Size, openapi.VolumeStatusFailed, "The disk of the volume is in the status "+disk.Status), nil
}

func told(v *store.Volume, size int64, status openapi.VolumeStatus, problem string) *openapi.Volume {
	volume := &openapi.Volume{ID: v.ID, Name: v.Name, SizeBytes: cmp.Or(size, v.SizeBytes), Status: status}
	if problem != "" {
		volume.Error = &problem
	}
	return volume
}

// changed: somebody has deleted the volume while it was looked at.
func changed(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return &ConflictError{"The volume is being deleted"}
	}
	return err
}

// unsuited are the characters the name of a disk should not have.
var unsuited = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// make asks the engine for the disk of a volume. It may have been asked before without an answer. The
// engine does not see that two requests at the same time are for one disk: it makes a disk of both, which
// stays locked for good. So the next one has to wait.
func (s *Service) make(ctx context.Context, v *store.Volume) (*openapi.Volume, error) {
	if s.unsettled(v) {
		return told(v, 0, openapi.VolumeStatusCreating, ""), nil
	}
	cluster, err := s.Store.Cluster(ctx, v.ClusterID)
	if err != nil {
		return nil, err
	}
	if err := s.Store.TryVolume(ctx, v, s.now()); err != nil {
		return nil, changed(err)
	}
	disk := engine.NewDisk{
		ID: v.ID.String(), Name: "ovks-" + cluster.ShortID + "-" + unsuited.ReplaceAllString(v.Name, "-"),
		Description: fmt.Sprintf("Volume of the Kubernetes cluster %s, ovks:cluster-id=%s", cluster.Name, cluster.ID),
		Size:        v.SizeBytes, StorageDomain: v.StorageDomainID.String(), Format: v.Format, Sparse: v.Sparse,
	}
	if v.DiskProfileID != nil {
		disk.DiskProfile = v.DiskProfileID.String()
	}
	err = s.Engine.AddDisk(ctx, disk)
	if clients.IsRefused(err) {
		_, missing := s.Engine.Disk(ctx, disk.ID)
		switch {
		case missing == nil: // of a request before this one
			err = nil
		case !clients.IsNotFound(missing):
			return nil, missing
		default:
			// the next request may choose another storage domain
			if err := s.Store.ForgetVolume(ctx, v); err != nil {
				return nil, err
			}
		}
	}
	if clients.NotCarriedOut(err) {
		// whoever asked may not wait any longer
		return nil, errors.Join(err, changed(s.Store.UntryVolume(context.WithoutCancel(ctx), v)))
	}
	if err != nil {
		return nil, refused(err)
	}
	return told(v, 0, openapi.VolumeStatusCreating, ""), changed(s.Store.SetVolumeMade(ctx, v))
}

// unsettled tells whether the disk of a volume may still appear.
func (s *Service) unsettled(v *store.Volume) bool {
	return !v.Made && v.TriedAt != nil && s.now().Sub(*v.TriedAt) < s.settle
}

// refused tells the cluster what the engine has against a request.
func refused(err error) error {
	switch {
	case engine.IsNoSpace(err):
		return &NoSpaceError{clients.Describe(err)}
	case clients.IsRefused(err):
		return &ConflictError{clients.Describe(err)}
	}
	return err
}

// Expand starts to make a volume larger, unless it is large enough.
func (s *Service) Expand(ctx context.Context, cluster uuid.UUID, id string, size int64) (*openapi.Volume, error) {
	v, err := s.volume(ctx, cluster, id)
	if err != nil {
		return nil, err
	}
	now, err := s.look(ctx, v)
	size = roundUp(size)
	if err != nil || now.Status == openapi.VolumeStatusExpanding || now.Status == openapi.VolumeStatusReady && now.SizeBytes >= size {
		return now, err
	}
	if now.Status != openapi.VolumeStatusReady {
		return nil, &ConflictError{"The volume is not ready"}
	}
	if err := s.Engine.ExpandDisk(ctx, v.ID.String(), size); err != nil {
		return nil, refused(err)
	}
	now.Status = openapi.VolumeStatusExpanding
	return now, s.Store.SetVolumeSize(ctx, v, size)
}

// Delete takes a step at deleting a volume and tells whether it is gone.
func (s *Service) Delete(ctx context.Context, cluster uuid.UUID, id string) (bool, error) {
	v, err := s.find(ctx, cluster, id)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return s.remove(ctx, v)
}

func (s *Service) remove(ctx context.Context, v *store.Volume) (bool, error) {
	disk, err := s.Engine.Disk(ctx, v.ID.String())
	gone := clients.IsNotFound(err)
	if err != nil && !gone {
		return false, err
	}
	// the engine would delete the disk of a VM that is down
	if len(disk.VMs) > 0 {
		return false, &ConflictError{"The volume is attached to the VM " + disk.VMs[0]}
	}
	err = s.Store.MarkVolumeDeleting(ctx, v)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if gone {
		if s.unsettled(v) {
			return false, nil
		}
		return true, s.Store.RemoveVolume(ctx, v)
	}
	if disk.Status == engine.DiskLocked {
		return false, nil
	}
	err = s.Engine.DeleteDisk(ctx, v.ID.String())
	if err == nil || clients.IsNotFound(err) || engine.IsBusy(err) {
		return false, nil
	}
	return false, refused(err)
}

// Clean takes a step at deleting what a cluster that is being deleted has left, and tells which
// volume it waits for, "" when none is left. If there is data on them, a user wanted it gone too: see
// store.DeleteCluster.
func (s *Service) Clean(ctx context.Context, cluster uuid.UUID) (string, error) {
	volumes, err := s.Store.Volumes(ctx, cluster)
	if err != nil {
		return "", err
	}
	left := ""
	for i := range volumes {
		gone, err := s.remove(ctx, &volumes[i])
		if err != nil {
			return "", fmt.Errorf("the volume %s: %w", volumes[i].Name, err)
		}
		if !gone {
			left = "the volume " + volumes[i].Name
		}
	}
	return left, nil
}

// Sweep takes a step at deleting the volumes nobody waits for, and tells whether there are more of them.
// The driver forgets a volume that was not made yet when it starts again, and nobody asks for its deletion
// when its claim is deleted then. Kubernetes has never got such a volume: there is no data on it.
func (s *Service) Sweep(ctx context.Context, cluster uuid.UUID) (bool, error) {
	volumes, err := s.Store.Volumes(ctx, cluster)
	if err != nil {
		return false, err
	}
	var errs []error
	n := 0
	for i := range volumes {
		v := &volumes[i]
		age := s.now().Sub(v.UpdatedAt)
		if v.State == store.VolumeReady || v.State == store.VolumeCreating && age < abandoned || v.State == store.VolumeDeleting && age < asked {
			continue
		}
		if n++; n > sweepAtOnce {
			return true, errors.Join(errs...)
		}
		if _, err := s.remove(ctx, v); err != nil {
			errs = append(errs, fmt.Errorf("the volume %s nobody waits for: %w", v.Name, err))
		}
	}
	return false, errors.Join(errs...)
}

// Attach gives a volume to a node.
func (s *Service) Attach(ctx context.Context, cluster uuid.UUID, id, node string) (*openapi.VolumeAttachment, error) {
	v, err := s.volume(ctx, cluster, id)
	if err != nil {
		return nil, err
	}
	vm, err := s.node(ctx, cluster, node)
	if err != nil {
		return nil, err
	}
	if v.State != store.VolumeReady {
		return nil, &ConflictError{"The volume is not ready"}
	}
	disk := v.ID.String()
	attachment, err := s.Engine.Attachment(ctx, vm, disk)
	if err == nil && !attachment.Active {
		return nil, &ConflictError{"The disk of the volume was deactivated in the VM: activate or detach it in the engine"}
	}
	if clients.IsNotFound(err) {
		attachment, err = s.attach(ctx, vm, disk)
	}
	if err != nil {
		return nil, err
	}
	status := openapi.VolumeAttachmentStatusAttached
	if !attachment.Active {
		status = openapi.VolumeAttachmentStatusAttaching
	}
	return &openapi.VolumeAttachment{DiskID: disk, DiskInterface: attachment.Interface, Status: status}, nil
}

func (s *Service) attach(ctx context.Context, vm, disk string) (engine.Attachment, error) {
	attachment, err := s.Engine.AttachDisk(ctx, vm, disk)
	if !clients.IsRefused(err) {
		return attachment, err
	}
	refusal := refused(err)
	// by a request at the same time
	if attachment, err = s.Engine.Attachment(ctx, vm, disk); err == nil || !clients.IsNotFound(err) {
		return attachment, err
	}
	if _, err := s.Engine.VM(ctx, vm); clients.IsNotFound(err) {
		return attachment, ErrNoNode
	}
	return attachment, refusal
}

// node checks that a VM is one of the cluster: it must not get at the others.
func (s *Service) node(ctx context.Context, cluster uuid.UUID, id string) (string, error) {
	vm, err := uuid.Parse(id)
	if err != nil {
		return "", ErrNoNode
	}
	_, err = s.Store.NodeOf(ctx, cluster, vm)
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrNoNode
	}
	return vm.String(), err
}

// Detach takes a volume away from a VM and tells whether it is not attached to it any more. Kubernetes
// gives the volume to another node then, so this is what the engine says, not what it was asked.
func (s *Service) Detach(ctx context.Context, cluster uuid.UUID, id, node string) (bool, error) {
	v, err := s.find(ctx, cluster, id)
	vm, invalid := uuid.Parse(node)
	if errors.Is(err, ErrNotFound) || err == nil && invalid != nil {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	attached := func() (bool, error) {
		_, err := s.Engine.Attachment(ctx, vm.String(), v.ID.String())
		if clients.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}
	still, err := attached()
	if err != nil {
		return false, err
	}
	var refusal error
	if still {
		if refusal = s.Engine.DetachDisk(ctx, vm.String(), v.ID.String()); refusal != nil && !clients.IsRefused(refusal) {
			return false, refusal
		}
		if still, err = attached(); err != nil {
			return false, err
		}
	}
	problem := ""
	if still && refusal != nil && !engine.IsBusy(refusal) {
		problem = clients.Describe(refusal)
	}
	if err := s.Store.SetVolumeProblem(ctx, v, vm, problem); err != nil {
		return false, err
	}
	if problem != "" {
		return false, &ConflictError{problem}
	}
	return !still, nil
}

// On returns the volumes of a cluster that are attached to a VM.
func (s *Service) On(ctx context.Context, cluster, vm uuid.UUID) ([]store.Volume, error) {
	volumes, err := s.Store.Volumes(ctx, cluster)
	if err != nil || len(volumes) == 0 {
		return nil, err
	}
	disks, err := s.Engine.DisksOf(ctx, vm.String())
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(volumes, func(v store.Volume) bool { return !slices.Contains(disks, v.ID.String()) }), nil
}

// Free takes the volumes away from a VM that does not run, so nobody writes to them. One the engine
// does not detach is told in an event, and is no error: ovirt-autoscaling tries it again before it
// deletes the VM.
func (s *Service) Free(ctx context.Context, cluster, vm uuid.UUID) error {
	volumes, err := s.On(ctx, cluster, vm)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		_, err := s.Detach(ctx, cluster, v.ID.String(), vm.String())
		var conflict *ConflictError
		if err != nil && !errors.As(err, &conflict) {
			return err
		}
	}
	return nil
}

func invalid(parameter, message string) error {
	return validation.Errors{{Field: "parameters." + parameter, Message: message}}
}
