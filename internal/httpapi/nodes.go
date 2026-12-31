package httpapi

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// Nodes answers the VMs of the clusters; *bootstrap.Service does.
type Nodes interface {
	Bootstrap(ctx context.Context, vm uuid.UUID, key, token secret.Text) (*openapi.BootstrapConfig, error)
	// Snapshot is the data a control plane node is to start with, and its size
	Snapshot(ctx context.Context, vm uuid.UUID, key, token secret.Text) (io.ReadCloser, int64, error)
	Report(ctx context.Context, report openapi.NodeReport, token secret.Text) error
}

type instanceTokenKey struct{}

// InstanceToken is the Authenticator of the nodes. It only takes the token along: whose it is can
// be told with the id of the VM, which is in the body.
func InstanceToken(r *http.Request) (*http.Request, error) {
	token := r.Header.Get("X-Auth-Token")
	if token == "" {
		return nil, &Error{Status: http.StatusUnauthorized, Detail: "X-Auth-Token with the instance token is missing"}
	}
	return r.WithContext(context.WithValue(r.Context(), instanceTokenKey{}, secret.New(token))), nil
}

func instanceTokenOf(ctx context.Context) secret.Text {
	token, _ := ctx.Value(instanceTokenKey{}).(secret.Text)
	return token
}

var errNoNodes = &Error{Status: http.StatusBadGateway, Detail: "The service is not connected to ovirt-autoscaling and the engine"}

// BootstrapNode tells a node how to join its cluster.
func (h handlers) BootstrapNode(ctx context.Context, request openapi.BootstrapNodeRequestObject) (openapi.BootstrapNodeResponseObject, error) {
	if h.Nodes == nil {
		return nil, errNoNodes
	}
	config, err := h.Nodes.Bootstrap(ctx, request.Body.VMID, secret.New(request.Body.BootstrapKey), instanceTokenOf(ctx))
	var wait *bootstrap.WaitError
	var tooMany *bootstrap.TooManyError
	switch {
	case errors.As(err, &wait):
		return openapi.BootstrapNode202Response{Headers: openapi.BootstrapNode202ResponseHeaders{RetryAfter: seconds(wait.After)}}, nil
	case errors.As(err, &tooMany):
		return openapi.BootstrapNode429JSONResponse{TooManyRequestsJSONResponse: slower(tooMany)}, nil
	case err != nil:
		return nil, h.nodeError(err)
	}
	return openapi.BootstrapNode200JSONResponse(*config), nil
}

// GetSnapshot gives a node the data of the backup its cluster goes back to.
func (h handlers) GetSnapshot(ctx context.Context, request openapi.GetSnapshotRequestObject) (openapi.GetSnapshotResponseObject, error) {
	if h.Nodes == nil {
		return nil, errNoNodes
	}
	data, size, err := h.Nodes.Snapshot(ctx, request.Body.VMID, secret.New(request.Body.BootstrapKey), instanceTokenOf(ctx))
	var tooMany *bootstrap.TooManyError
	switch {
	case errors.As(err, &tooMany):
		return openapi.GetSnapshot429JSONResponse{TooManyRequestsJSONResponse: slower(tooMany)}, nil
	case err != nil:
		return nil, h.nodeError(err)
	}
	return openapi.GetSnapshot200ApplicationOctetStreamResponse{Body: data, ContentLength: size}, nil
}

// ReportNode takes how far a node is.
func (h handlers) ReportNode(ctx context.Context, request openapi.ReportNodeRequestObject) (openapi.ReportNodeResponseObject, error) {
	if h.Nodes == nil {
		return nil, errNoNodes
	}
	err := h.Nodes.Report(ctx, *request.Body, instanceTokenOf(ctx))
	var tooMany *bootstrap.TooManyError
	switch {
	case errors.As(err, &tooMany):
		return openapi.ReportNode429JSONResponse{TooManyRequestsJSONResponse: slower(tooMany)}, nil
	case err != nil:
		return nil, h.nodeError(err)
	}
	return openapi.ReportNode204Response{}, nil
}

func slower(err *bootstrap.TooManyError) openapi.TooManyRequestsJSONResponse {
	return openapi.TooManyRequestsJSONResponse{
		Body:    openapi.Error{Detail: "Too many requests"},
		Headers: openapi.TooManyRequestsResponseHeaders{RetryAfter: seconds(err.After)},
	}
}

func seconds(d time.Duration) int32 { return int32(math.Ceil(d.Seconds())) }

// nodeError makes the answer from an error. What does not work, and where, is in the log only.
func (h handlers) nodeError(err error) error {
	var forbidden *bootstrap.ForbiddenError
	var unavailable *bootstrap.UnavailableError
	switch {
	case errors.Is(err, bootstrap.ErrUnauthorized):
		return &Error{Status: http.StatusUnauthorized, Detail: "The instance token is not valid"}
	case errors.As(err, &forbidden):
		return &Error{Status: http.StatusForbidden, Detail: forbidden.Reason}
	case errors.As(err, &unavailable):
		h.Logger.WithError(err).Warn("a node could not be answered")
		return &Error{Status: http.StatusBadGateway, Detail: "Not available now: " + unavailable.What}
	}
	return err
}
