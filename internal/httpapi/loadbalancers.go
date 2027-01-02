package httpapi

import (
	"context"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// ListLoadBalancers returns the application load balancers of a cluster.
func (h handlers) ListLoadBalancers(ctx context.Context, request openapi.ListLoadBalancersRequestObject) (openapi.ListLoadBalancersResponseObject, error) {
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	items, err := h.Clusters.LoadBalancers(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	return append(openapi.ListLoadBalancers200JSONResponse{}, items...), nil
}
