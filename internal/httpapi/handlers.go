package httpapi

import (
	"context"
	"net/http"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
)

// controlPlaneReplicas are the sizes of a control plane the service can create.
var controlPlaneReplicas = []int32{1}

// handlers are the operations of the contract. A request reaches them authorized and valid.
type handlers struct{ unimplemented }

// GetInfo tells the truth about today: there is no controller and no client of another service.
func (handlers) GetInfo(context.Context, openapi.GetInfoRequestObject) (openapi.GetInfoResponseObject, error) {
	return openapi.GetInfo200JSONResponse{
		Version:              version.Version,
		Commit:               version.Commit,
		Controller:           openapi.ControllerInfo{Healthy: false},
		Dependencies:         []openapi.Dependency{},
		ControlPlaneReplicas: controlPlaneReplicas,
	}, nil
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
