package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func versionOf(row *store.KubernetesVersion) openapi.KubernetesVersion {
	v := openapi.KubernetesVersion{Version: row.Version, Status: row.Status, DefaultOs: row.DefaultOS, Images: []openapi.NodeImage{}}
	for _, image := range row.Images {
		v.Images = append(v.Images, openapi.NodeImage{
			Os: image.OS, Architecture: openapi.NodeArchitectureAmd64, Patch: image.Patch, TemplateID: image.TemplateID,
		})
	}
	if image := row.Image(row.DefaultOS); image != nil {
		v.Patch, v.TemplateID = image.Patch, image.TemplateID
	}
	return v
}

// systems are the operating systems of a version, for a message.
func systems(row *store.KubernetesVersion) string {
	names := make([]string, len(row.Images))
	for i := range row.Images {
		names[i] = row.Images[i].OS
	}
	return strings.Join(names, ", ")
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
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := bootstrap.CheckVersion(request.Body.Version); err != nil {
		return nil, invalid("version", err.Error())
	}
	if err := h.checkTemplate(ctx, request.Body.TemplateID); err != nil {
		return nil, err
	}
	row := &store.KubernetesVersion{
		Version: request.Body.Version, Status: request.Body.Status, DefaultOS: request.Body.Os,
		Images: []store.KubernetesVersionImage{{OS: request.Body.Os, Patch: request.Body.Patch, TemplateID: request.Body.TemplateID}},
	}
	if err := h.Clusters.AddVersion(ctx, row, user); err != nil {
		return nil, versionError(err)
	}
	return openapi.CreateKubernetesVersion201JSONResponse(versionOf(row)), nil
}

// UpdateKubernetesVersion changes a version. The clusters there are stay as they are.
func (h handlers) UpdateKubernetesVersion(ctx context.Context, request openapi.UpdateKubernetesVersionRequestObject) (openapi.UpdateKubernetesVersionResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.Version(ctx, request.Version)
	if err != nil {
		return nil, versionError(err)
	}
	if os := request.Body.DefaultOs; os != nil {
		row.DefaultOS = *os
	}
	if request.Body.Status != nil {
		row.Status = *request.Body.Status
	}
	err = h.Clusters.UpdateVersion(ctx, row, user)
	if errors.Is(err, store.ErrNoImage) {
		return nil, invalid("default_os", "the version has no image of it, only of: "+systems(row))
	}
	if err != nil {
		return nil, versionError(err)
	}
	return openapi.UpdateKubernetesVersion200JSONResponse(versionOf(row)), nil
}

// DeleteKubernetesVersion takes a version out of the catalog.
func (h handlers) DeleteKubernetesVersion(ctx context.Context, request openapi.DeleteKubernetesVersionRequestObject) (openapi.DeleteKubernetesVersionResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.Clusters.DeleteVersion(ctx, request.Version, user); err != nil {
		return nil, versionError(err)
	}
	return openapi.DeleteKubernetesVersion204Response{}, nil
}

// PutKubernetesVersionImage adds or replaces an image of a version. The VMs there are stay as they
// are.
func (h handlers) PutKubernetesVersionImage(ctx context.Context, request openapi.PutKubernetesVersionImageRequestObject) (openapi.PutKubernetesVersionImageResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.Version(ctx, request.Version)
	if err != nil {
		return nil, versionError(err)
	}
	if old := row.Image(request.Os); old == nil || old.TemplateID != request.Body.TemplateID {
		if err := h.checkTemplate(ctx, request.Body.TemplateID); err != nil {
			return nil, err
		}
	}
	if err := h.Clusters.PutVersionImage(ctx, &store.KubernetesVersionImage{
		Version: request.Version, OS: request.Os, Patch: request.Body.Patch, TemplateID: request.Body.TemplateID,
	}, user); err != nil {
		return nil, versionError(err)
	}
	if row, err = h.Clusters.Version(ctx, request.Version); err != nil {
		return nil, versionError(err)
	}
	return openapi.PutKubernetesVersionImage200JSONResponse(versionOf(row)), nil
}

// DeleteKubernetesVersionImage takes an image out of a version.
func (h handlers) DeleteKubernetesVersionImage(ctx context.Context, request openapi.DeleteKubernetesVersionImageRequestObject) (openapi.DeleteKubernetesVersionImageResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	switch err := h.Clusters.DeleteVersionImage(ctx, request.Version, request.Os, user); {
	case errors.Is(err, store.ErrNotFound):
		return nil, &Error{Status: http.StatusNotFound, Detail: "The version has no such image"}
	case errors.Is(err, store.ErrInUse):
		return nil, &Error{Status: http.StatusConflict, Detail: "A cluster or a node group has this image, or it is the default one of the version"}
	case err != nil:
		return nil, err
	}
	return openapi.DeleteKubernetesVersionImage204Response{}, nil
}
