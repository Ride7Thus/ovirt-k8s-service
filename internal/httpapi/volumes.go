package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

// What the token of the CSI driver has to be for, and of whom.
const (
	volumeAudience = "ovks-csi"
	volumeAccount  = "system:serviceaccount:kube-system:ovks-csi-controller"
)

// Volumes makes the volumes of the clusters; *volumes.Service does.
type Volumes interface {
	StorageDomains() []string
	Create(ctx context.Context, cluster uuid.UUID, request *openapi.VolumeCreate) (*openapi.Volume, error)
	Get(ctx context.Context, cluster uuid.UUID, id string) (*openapi.Volume, error)
	Expand(ctx context.Context, cluster uuid.UUID, id string, size int64) (*openapi.Volume, error)
	// Delete tells whether the volume is gone
	Delete(ctx context.Context, cluster uuid.UUID, id string) (bool, error)
	Attach(ctx context.Context, cluster uuid.UUID, id, node string) (*openapi.VolumeAttachment, error)
	// Detach tells whether the volume is not attached to the node any more
	Detach(ctx context.Context, cluster uuid.UUID, id, node string) (bool, error)
}

// VolumeToken is the Authenticator of the CSI drivers. The cluster in the path is the only one a token
// is good for: it is checked with the key of its service accounts.
func VolumeToken(secrets pki.Secrets) Authenticator {
	return func(r *http.Request) (*http.Request, error) {
		refuse := func(why string) (*http.Request, error) {
			return nil, &Error{Status: http.StatusUnauthorized, Detail: "Not signed in: " + why}
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			return refuse("there is no bearer token")
		}
		const foreign = "the token is not one of this cluster"
		cluster, err := uuid.Parse(r.PathValue("cluster_id"))
		if err != nil {
			return refuse(foreign)
		}
		bundle, err := pki.Load(r.Context(), secrets, cluster)
		if errors.Is(err, store.ErrNotFound) {
			return refuse(foreign)
		}
		if err != nil {
			return nil, err
		}
		if err := bundle.CheckServiceAccountToken(secret.New(token), volumeAudience, volumeAccount, time.Now()); err != nil {
			return refuse(err.Error())
		}
		return r, nil
	}
}

var errNoVolumes = &Error{Status: http.StatusBadGateway, Detail: "The service is not connected to the engine"}

// volumeError makes the answer from an error.
func volumeError(err error) error {
	var conflict *volumes.ConflictError
	var full *volumes.NoSpaceError
	switch {
	case errors.Is(err, volumes.ErrNotFound):
		return &Error{Status: http.StatusNotFound, Detail: "Volume not found"}
	case errors.Is(err, volumes.ErrNoNode):
		return &Error{Status: http.StatusNotFound, Detail: "The cluster has no such node"}
	case errors.As(err, &conflict):
		return &Error{Status: http.StatusConflict, Detail: conflict.Reason}
	case errors.As(err, &full):
		return &Error{Status: http.StatusInsufficientStorage, Detail: full.Reason}
	}
	return err
}

// GetVolumeService tells the driver that its token is good.
func (h handlers) GetVolumeService(context.Context, openapi.GetVolumeServiceRequestObject) (openapi.GetVolumeServiceResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	return openapi.GetVolumeService200JSONResponse{StorageDomains: h.Volumes.StorageDomains()}, nil
}

// CreateVolume makes a volume, or returns the one with the name.
func (h handlers) CreateVolume(ctx context.Context, request openapi.CreateVolumeRequestObject) (openapi.CreateVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	v, err := h.Volumes.Create(ctx, request.ClusterID, request.Body)
	if err != nil {
		return nil, volumeError(err)
	}
	return openapi.CreateVolume200JSONResponse(*v), nil
}

// GetVolume returns a volume.
func (h handlers) GetVolume(ctx context.Context, request openapi.GetVolumeRequestObject) (openapi.GetVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	v, err := h.Volumes.Get(ctx, request.ClusterID, request.VolumeID)
	if err != nil {
		return nil, volumeError(err)
	}
	return openapi.GetVolume200JSONResponse(*v), nil
}

// ExpandVolume makes a volume larger.
func (h handlers) ExpandVolume(ctx context.Context, request openapi.ExpandVolumeRequestObject) (openapi.ExpandVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	v, err := h.Volumes.Expand(ctx, request.ClusterID, request.VolumeID, request.Body.SizeBytes)
	if err != nil {
		return nil, volumeError(err)
	}
	return openapi.ExpandVolume200JSONResponse(*v), nil
}

// DeleteVolume deletes a volume with its data.
func (h handlers) DeleteVolume(ctx context.Context, request openapi.DeleteVolumeRequestObject) (openapi.DeleteVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	gone, err := h.Volumes.Delete(ctx, request.ClusterID, request.VolumeID)
	switch {
	case err != nil:
		return nil, volumeError(err)
	case gone:
		return openapi.DeleteVolume204Response{}, nil
	}
	return openapi.DeleteVolume202Response{}, nil
}

// AttachVolume gives a volume to a node.
func (h handlers) AttachVolume(ctx context.Context, request openapi.AttachVolumeRequestObject) (openapi.AttachVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	a, err := h.Volumes.Attach(ctx, request.ClusterID, request.VolumeID, request.NodeID)
	if err != nil {
		return nil, volumeError(err)
	}
	return openapi.AttachVolume200JSONResponse(*a), nil
}

// DetachVolume takes a volume away from a node.
func (h handlers) DetachVolume(ctx context.Context, request openapi.DetachVolumeRequestObject) (openapi.DetachVolumeResponseObject, error) {
	if h.Volumes == nil {
		return nil, errNoVolumes
	}
	gone, err := h.Volumes.Detach(ctx, request.ClusterID, request.VolumeID, request.NodeID)
	switch {
	case err != nil:
		return nil, volumeError(err)
	case gone:
		return openapi.DetachVolume204Response{}, nil
	}
	return openapi.DetachVolume202Response{}, nil
}
