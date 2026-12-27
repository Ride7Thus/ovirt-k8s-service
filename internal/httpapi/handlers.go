package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
)

// controlPlaneReplicas are the sizes of a control plane the service can create.
var controlPlaneReplicas = []int32{1}

// handlers are the operations of the contract. A request reaches them authorized and valid.
type handlers struct {
	unimplemented
	Options
}

// GetInfo answers without the database too: then no controller can be active.
func (h handlers) GetInfo(ctx context.Context, _ openapi.GetInfoRequestObject) (openapi.GetInfoResponseObject, error) {
	asking, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	active, err := h.ControllerActive(asking)
	if err != nil {
		h.Logger.WithError(err).Warn("the state of the controller is not known")
	}
	return openapi.GetInfo200JSONResponse{
		Version:              version.Version,
		Commit:               version.Commit,
		Controller:           openapi.ControllerInfo{Healthy: active},
		Dependencies:         h.Neighbours.Dependencies(),
		ControlPlaneReplicas: controlPlaneReplicas,
	}, nil
}

// CreateCluster refuses while a service it needs is missing or too old. The rest is still to be
// written.
func (h handlers) CreateCluster(ctx context.Context, request openapi.CreateClusterRequestObject) (openapi.CreateClusterResponseObject, error) {
	if err := h.Neighbours.Ready(); err != nil {
		return nil, &Error{Status: http.StatusBadGateway, Detail: err.Error()}
	}
	return h.unimplemented.CreateCluster(ctx, request)
}

// checkRules applies the rules the contract cannot express, before every handler.
func checkRules(next openapi.StrictHandlerFunc, _ string) openapi.StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		var errs validation.Errors
		switch q := request.(type) {
		case openapi.CreateClusterRequestObject:
			errs = validation.ClusterCreate(q.Body, controlPlaneReplicas)
		case openapi.UpdateClusterRequestObject:
			errs = validation.ClusterUpdate(q.Body)
		case openapi.CreateKubernetesVersionRequestObject:
			errs = validation.KubernetesVersionCreate(q.Body)
		case openapi.UpdateKubernetesVersionRequestObject:
			errs = validation.KubernetesVersionUpdate(q.Version, q.Body)
		case openapi.CreateNodeGroupRequestObject:
			errs = validation.NodeGroupCreate(q.Body)
		case openapi.UpdateNodeGroupRequestObject:
			errs = validation.NodeGroupUpdate(q.Body)
		}
		if len(errs) > 0 {
			return nil, errs
		}
		return next(ctx, w, r, request)
	}
}
