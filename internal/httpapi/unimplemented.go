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

func (unimplemented) ReceiveAutoscalingMessage(context.Context, openapi.ReceiveAutoscalingMessageRequestObject) (openapi.ReceiveAutoscalingMessageResponseObject, error) {
	return nil, errNotImplemented
}
