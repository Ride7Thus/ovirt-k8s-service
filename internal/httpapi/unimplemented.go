package httpapi

import (
	"context"
	"net/http"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

var errNotImplemented = &Error{Status: http.StatusNotImplemented, Detail: "Not implemented yet"}

// unimplemented answers 501 to the operations of the contract that are still to be written.
// Remove a method here when handlers gets it.
type unimplemented struct{}

func (unimplemented) CreateToken(context.Context, openapi.CreateTokenRequestObject) (openapi.CreateTokenResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ListKubernetesVersions(context.Context, openapi.ListKubernetesVersionsRequestObject) (openapi.ListKubernetesVersionsResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) CreateKubernetesVersion(context.Context, openapi.CreateKubernetesVersionRequestObject) (openapi.CreateKubernetesVersionResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) GetKubernetesVersion(context.Context, openapi.GetKubernetesVersionRequestObject) (openapi.GetKubernetesVersionResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) UpdateKubernetesVersion(context.Context, openapi.UpdateKubernetesVersionRequestObject) (openapi.UpdateKubernetesVersionResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) DeleteKubernetesVersion(context.Context, openapi.DeleteKubernetesVersionRequestObject) (openapi.DeleteKubernetesVersionResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ListClusters(context.Context, openapi.ListClustersRequestObject) (openapi.ListClustersResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) CreateCluster(context.Context, openapi.CreateClusterRequestObject) (openapi.CreateClusterResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) GetCluster(context.Context, openapi.GetClusterRequestObject) (openapi.GetClusterResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) UpdateCluster(context.Context, openapi.UpdateClusterRequestObject) (openapi.UpdateClusterResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) DeleteCluster(context.Context, openapi.DeleteClusterRequestObject) (openapi.DeleteClusterResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) CreateKubeconfig(context.Context, openapi.CreateKubeconfigRequestObject) (openapi.CreateKubeconfigResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ListNodes(context.Context, openapi.ListNodesRequestObject) (openapi.ListNodesResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ListEvents(context.Context, openapi.ListEventsRequestObject) (openapi.ListEventsResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ListNodeGroups(context.Context, openapi.ListNodeGroupsRequestObject) (openapi.ListNodeGroupsResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) CreateNodeGroup(context.Context, openapi.CreateNodeGroupRequestObject) (openapi.CreateNodeGroupResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) GetNodeGroup(context.Context, openapi.GetNodeGroupRequestObject) (openapi.GetNodeGroupResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) UpdateNodeGroup(context.Context, openapi.UpdateNodeGroupRequestObject) (openapi.UpdateNodeGroupResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) DeleteNodeGroup(context.Context, openapi.DeleteNodeGroupRequestObject) (openapi.DeleteNodeGroupResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) BootstrapNode(context.Context, openapi.BootstrapNodeRequestObject) (openapi.BootstrapNodeResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ReportNode(context.Context, openapi.ReportNodeRequestObject) (openapi.ReportNodeResponseObject, error) {
	return nil, errNotImplemented
}

func (unimplemented) ReceiveAutoscalingMessage(context.Context, openapi.ReceiveAutoscalingMessageRequestObject) (openapi.ReceiveAutoscalingMessageResponseObject, error) {
	return nil, errNotImplemented
}
