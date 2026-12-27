package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// CreateKubeconfig issues a kubeconfig. The service does not keep it, but the events of the
// cluster tell who got one.
func (h handlers) CreateKubeconfig(ctx context.Context, request openapi.CreateKubeconfigRequestObject) (openapi.CreateKubeconfigResponseObject, error) {
	user := userOf(ctx)
	if user == "" {
		return nil, errors.New("the authenticator told no user")
	}
	cluster, err := h.Clusters.Cluster(ctx, request.ClusterID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Error{Status: http.StatusNotFound, Detail: "Cluster not found"}
	}
	if err != nil {
		return nil, err
	}
	if cluster.APISeenAt == nil || cluster.Endpoint == nil {
		return nil, &Error{Status: http.StatusConflict, Detail: "The API of the cluster is not up yet"}
	}
	authorities, err := pki.Load(ctx, h.Clusters, cluster.ID)
	if err != nil {
		return nil, fmt.Errorf("the certificate authorities of the cluster %s: %w", cluster.ID, err)
	}
	ttl := time.Duration(request.Body.TTLHours) * time.Hour
	file, expires, err := authorities.AdminKubeconfig(cluster.Name, *cluster.Endpoint, user, ttl)
	if err != nil {
		return nil, err
	}
	// before the answer: nobody gets one without a trace
	if err := h.Clusters.AddEvent(ctx, store.Event{
		ClusterID: cluster.ID, Type: openapi.EventTypeNormal, Reason: "KubeconfigIssued", UserName: &user,
		Message: "A kubeconfig was issued, valid until " + expires.Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}
	return openapi.CreateKubeconfig201JSONResponse{Kubeconfig: file.Reveal(), ExpiresAt: expires}, nil
}
