package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func versionOf(row *store.KubernetesVersion) openapi.KubernetesVersion {
	return openapi.KubernetesVersion{Version: row.Version, Patch: row.Patch, TemplateID: row.TemplateID, Status: row.Status}
}

func versionError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &Error{Status: http.StatusNotFound, Detail: "Kubernetes version not found"}
	case errors.Is(err, store.ErrExists):
		return &Error{Status: http.StatusConflict, Detail: "This version is in the catalog already"}
	case errors.Is(err, store.ErrInUse):
		return &Error{Status: http.StatusConflict, Detail: "A cluster has this version"}
	}
	return err
}

// ListKubernetesVersions returns the catalog.
func (h handlers) ListKubernetesVersions(ctx context.Context, _ openapi.ListKubernetesVersionsRequestObject) (openapi.ListKubernetesVersionsResponseObject, error) {
	rows, err := h.Clusters.Versions(ctx)
	if err != nil {
		return nil, err
	}
	list := openapi.ListKubernetesVersions200JSONResponse{}
	for i := range rows {
		list = append(list, versionOf(&rows[i]))
	}
	return list, nil
}

// GetKubernetesVersion returns a version.
func (h handlers) GetKubernetesVersion(ctx context.Context, request openapi.GetKubernetesVersionRequestObject) (openapi.GetKubernetesVersionResponseObject, error) {
	row, err := h.Clusters.Version(ctx, request.Version)
	if err != nil {
		return nil, versionError(err)
	}
	return openapi.GetKubernetesVersion200JSONResponse(versionOf(row)), nil
}

// CreateKubernetesVersion adds a version.
func (h handlers) CreateKubernetesVersion(ctx context.Context, request openapi.CreateKubernetesVersionRequestObject) (openapi.CreateKubernetesVersionResponseObject, error) {
	if err := h.checkTemplate(ctx, request.Body.TemplateID); err != nil {
		return nil, err
	}
	row := &store.KubernetesVersion{
		Version: request.Body.Version, Patch: request.Body.Patch, TemplateID: request.Body.TemplateID, Status: request.Body.Status,
	}
	if err := h.Clusters.AddVersion(ctx, row); err != nil {
		return nil, versionError(err)
	}
	return openapi.CreateKubernetesVersion201JSONResponse(versionOf(row)), nil
}

// UpdateKubernetesVersion changes a version. The VMs there are stay as they are.
func (h handlers) UpdateKubernetesVersion(ctx context.Context, request openapi.UpdateKubernetesVersionRequestObject) (openapi.UpdateKubernetesVersionResponseObject, error) {
	row, err := h.Clusters.Version(ctx, request.Version)
	if err != nil {
		return nil, versionError(err)
	}
	if id := request.Body.TemplateID; id != nil && *id != row.TemplateID {
		if err := h.checkTemplate(ctx, *id); err != nil {
			return nil, err
		}
		row.TemplateID = *id
	}
	if request.Body.Patch != nil {
		row.Patch = *request.Body.Patch
	}
	if request.Body.Status != nil {
		row.Status = *request.Body.Status
	}
	if err := h.Clusters.UpdateVersion(ctx, row); err != nil {
		return nil, versionError(err)
	}
	return openapi.UpdateKubernetesVersion200JSONResponse(versionOf(row)), nil
}

// DeleteKubernetesVersion takes a version out of the catalog.
func (h handlers) DeleteKubernetesVersion(ctx context.Context, request openapi.DeleteKubernetesVersionRequestObject) (openapi.DeleteKubernetesVersionResponseObject, error) {
	if err := h.Clusters.DeleteVersion(ctx, request.Version); err != nil {
		return nil, versionError(err)
	}
	return openapi.DeleteKubernetesVersion204Response{}, nil
}
