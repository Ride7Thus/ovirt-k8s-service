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
