// Package httpapi is the HTTP API of the service. The paths, who may call them and what a request
// looks like come from the contract in api/openapi.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

// maxBody is far more than any request of the contract needs.
const maxBody = 1 << 20

// Clusters keeps the clusters; *store.Store does.
type Clusters interface {
	pki.Secrets
	Cluster(ctx context.Context, id uuid.UUID) (*store.Cluster, error)
	Clusters(ctx context.Context) ([]store.Cluster, error)
	AddCluster(ctx context.Context, row *store.Cluster, user string) error
	ChangeCluster(ctx context.Context, id uuid.UUID, user string, change func(*store.Cluster)) (*store.Cluster, error)
	DeleteCluster(ctx context.Context, id uuid.UUID, user string, volumes bool) (*store.Cluster, error)
	ClusterSteps(ctx context.Context, clusters ...uuid.UUID) (map[uuid.UUID][]store.ClusterStep, error)
	Resources(ctx context.Context, clusters ...uuid.UUID) ([]store.Resource, error)
	NodeGroups(ctx context.Context, clusters ...uuid.UUID) ([]store.NodeGroup, error)
	NodeGroup(ctx context.Context, id uuid.UUID) (*store.NodeGroup, error)
	AddNodeGroup(ctx context.Context, row *store.NodeGroup, user string) error
	ChangeNodeGroup(ctx context.Context, id uuid.UUID, user string, change func(*store.NodeGroup) error) (*store.NodeGroup, error)
	UpgradeNodeGroup(ctx context.Context, id uuid.UUID, user string) (*store.NodeGroup, error)
	AddBackup(ctx context.Context, cluster uuid.UUID, reason openapi.BackupReason, user string) (*store.Backup, error)
	Backups(ctx context.Context, cluster uuid.UUID) ([]store.Backup, error)
	LoadBalancers(ctx context.Context, cluster uuid.UUID) ([]openapi.LoadBalancer, error)
	RestoreCluster(ctx context.Context, id, backup uuid.UUID, user string) (*store.Cluster, error)
	UpgradeCluster(ctx context.Context, id uuid.UUID, version, user string) (*store.Cluster, error)
	DeleteNodeGroup(ctx context.Context, id uuid.UUID, user string, now bool) (*store.NodeGroup, error)
	// TouchGroup has the controller look at the cluster of a group of ovirt-autoscaling now
	TouchGroup(ctx context.Context, group uuid.UUID) (bool, error)
	Nodes(ctx context.Context, clusters ...uuid.UUID) ([]store.Node, error)
	AddEvent(ctx context.Context, event store.Event) error
	Events(ctx context.Context, cluster uuid.UUID, limit int) ([]store.Event, error)
	AllEvents(ctx context.Context, limit int) ([]store.Event, error)

	Versions(ctx context.Context) ([]store.KubernetesVersion, error)
	Version(ctx context.Context, version string) (*store.KubernetesVersion, error)
	AddVersion(ctx context.Context, row *store.KubernetesVersion, user string) error
	UpdateVersion(ctx context.Context, row *store.KubernetesVersion, user string) error
	DeleteVersion(ctx context.Context, version, user string) error
	PutVersionImage(ctx context.Context, row *store.KubernetesVersionImage, user string) error
	DeleteVersionImage(ctx context.Context, version, os, user string) error
}

// Neighbours tells how the services are that this one works with.
type Neighbours interface {
	Dependencies() []openapi.Dependency
	// Ready tells why no cluster can be created now; anybody may read the text
	Ready() error
	// CheckCluster tells what is wrong with the networks of a new cluster, as validation.Errors
	CheckCluster(ctx context.Context, cluster *store.Cluster) error
	// CheckNodeGroup tells what is wrong with the network of a new node group, as validation.Errors
	CheckNodeGroup(ctx context.Context, cluster *store.Cluster, group *store.NodeGroup) error
	// CheckTemplate tells whether VMs can be made from a template, as validation.Errors
	CheckTemplate(ctx context.Context, id uuid.UUID) error
	// CheckDisk tells whether a VM made from a template can have a disk of that size, as
	// validation.Errors for the field
	CheckDisk(ctx context.Context, field string, template uuid.UUID, gigabytes int32) error
	// CheckRoom tells whether a group can have that many VMs of a size, as validation.Errors
	CheckRoom(ctx context.Context, fields neighbours.MachineFields, cpu, gigabytes, number int32) error
}

// Options is what the API works with.
type Options struct {
	Logger *logrus.Logger
	// Started is when the service started
	Started time.Time
	// Metrics answers GET /metrics; nil: there are none
	Metrics http.Handler
	// ControllerActive tells whether an instance of the service has the active controller
	ControllerActive func(context.Context) (bool, error)
	// Clusters is where the clusters are kept
	Clusters Clusters
	// ThinClusterMax is how many workers a cluster with one control plane node can have
	ThinClusterMax int32
	// LoadBalancers: a Gateway in a cluster gets an application load balancer
	LoadBalancers bool
	// Neighbours are the services this one works with
	Neighbours Neighbours
	// Nodes answers the VMs of the clusters; nil when a service it needs is not configured
	Nodes Nodes
	// Volumes makes the volumes of the clusters; nil without an engine
	Volumes Volumes
	// Backups has the files of the backups
	Backups Backups
	// Users signs users in; nil without an engine
	Users Users
	// Authenticators by the name of a security scheme of the contract. An operation none of
	// whose schemes is here cannot be called.
	Authenticators map[string]Authenticator
}

// Authenticator checks the credentials of a request and returns the request to go on with, which
// may carry the caller in its context. A refusal is an *Error with 401 or 403.
type Authenticator func(*http.Request) (*http.Request, error)

type userKey struct{}

// WithUser puts the name of the caller, "admin@internal", into the context of a request. The
// authenticator of the users does it.
func WithUser(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, userKey{}, name)
}

func userOf(ctx context.Context) string {
	name, _ := ctx.Value(userKey{}).(string)
	return name
}

// Error is an answer other than success; handlers return it.
type Error struct {
	Status int
	Detail string
}

func (e *Error) Error() string { return e.Detail }

// parallelVolumes is how many requests for volumes are answered at once, of all clusters: they must not
// take all turns at the engine from the clusters themselves.
const parallelVolumes = 5

type api struct {
	Options
	volumes chan struct{}
}

// New returns the handler of all paths.
func New(options Options) (http.Handler, error) {
	return newHandler(options, handlers{Options: options})
}

func newHandler(options Options, server openapi.StrictServerInterface) (http.Handler, error) {
	a := &api{Options: options, volumes: make(chan struct{}, parallelVolumes)}
	operations, err := operations()
	if err != nil {
		return nil, err
	}
	generated := openapi.Handler(openapi.NewStrictHandlerWithOptions(server,
		[]openapi.StrictMiddlewareFunc{checkRules}, openapi.StrictHTTPServerOptions{
			RequestErrorHandlerFunc:  a.writeError,
			ResponseErrorHandlerFunc: a.writeError,
		}))

	mux := http.NewServeMux()
	for _, op := range operations {
		mux.Handle(op.route.Method+" "+op.route.Path, a.guard(op, generated))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		a.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	if options.Metrics != nil {
		mux.Handle("GET /metrics", options.Metrics)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.writeError(w, r, &Error{Status: http.StatusNotFound, Detail: "Not found"})
	})
	return logRequests(options.Logger, mux), nil
}

// Split returns the paths for everybody and the ones for the VMs of the clusters, which are served at
// another address: neither answers the paths of the other.
func Split(all http.Handler, logger *logrus.Logger) (public, clusters http.Handler) {
	a := &api{Options: Options{Logger: logger}}
	only := func(wanted bool) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (strings.HasPrefix(r.URL.Path, "/node/") || strings.HasPrefix(r.URL.Path, "/csi/")) != wanted {
				a.writeError(w, r, &Error{Status: http.StatusNotFound, Detail: "Not found"})
				return
			}
			all.ServeHTTP(w, r)
		})
	}
	return only(false), only(true)
}

// guard lets a request through to next when the caller is allowed and, only then looked at, the
// request is valid.
func (a *api) guard(op operation, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// answers hold tokens and kubeconfigs
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		r, err := a.authenticate(op, r)
		if err == nil {
			err = op.validate(r)
		}
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		if strings.HasPrefix(op.route.Path, "/csi/") {
			select {
			case a.volumes <- struct{}{}:
				defer func() { <-a.volumes }()
			case <-r.Context().Done():
				// the driver does not wait any longer, and asks again
				a.writeError(w, r, &Error{Status: http.StatusServiceUnavailable, Detail: "Too many volumes are being changed"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *api) authenticate(op operation, r *http.Request) (*http.Request, error) {
	if len(op.security) == 0 {
		return r, nil
	}
	for _, scheme := range op.security {
		if check := a.Authenticators[scheme]; check != nil {
			authenticated, err := check(r)
			if err != nil {
				return r, err
			}
			return authenticated, nil
		}
	}
	// Without an engine nobody can sign in, and this tells what is missing.
	if op.route.Operation.OperationID == "getInfo" {
		return r, nil
	}
	return r, &Error{Status: http.StatusServiceUnavailable, Detail: "The authorization of this path is not set up"}
}

// writeError answers with an error. One that is not meant for the client only goes to the log.
func (a *api) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var (
		answer   *Error
		invalid  validation.Errors
		tooLarge *http.MaxBytesError
	)
	switch {
	case errors.As(err, &answer):
		a.writeJSON(w, answer.Status, openapi.Error{Detail: answer.Detail})
	case errors.As(err, &invalid):
		fields := []openapi.FieldError(invalid)
		a.writeJSON(w, http.StatusUnprocessableEntity, openapi.Error{Detail: invalid.Error(), Errors: &fields})
	case errors.As(err, &tooLarge):
		a.writeJSON(w, http.StatusRequestEntityTooLarge, openapi.Error{Detail: "The request is too large"})
	case store.IsUnavailable(err):
		a.Logger.WithError(err).WithFields(logrus.Fields{"method": r.Method, "path": r.URL.Path}).Warn("the database does not serve")
		a.writeJSON(w, http.StatusServiceUnavailable, openapi.Error{Detail: "The database of the service is not available"})
	case clients.Describe(err) != "":
		a.Logger.WithError(err).WithFields(logrus.Fields{"method": r.Method, "path": r.URL.Path}).Warn("a service has failed")
		a.writeJSON(w, http.StatusBadGateway, openapi.Error{Detail: clients.Describe(err)})
	default:
		a.Logger.WithError(err).WithFields(logrus.Fields{"method": r.Method, "path": r.URL.Path}).Error("request failed")
		a.writeJSON(w, http.StatusInternalServerError, openapi.Error{Detail: "Internal error"})
	}
}

func (a *api) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		a.Logger.WithError(err).Debug("the answer was not sent")
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// logRequests logs the path without the query, and never headers or bodies: they hold tokens.
func logRequests(logger *logrus.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		took := time.Since(start)
		metrics.Answer(r.Method, recorder.status, took)
		level := logrus.InfoLevel
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			level = logrus.DebugLevel
		}
		logger.WithFields(logrus.Fields{
			"method": r.Method, "path": r.URL.Path,
			"status": recorder.status, "duration_ms": took.Milliseconds(),
		}).Log(level, "request")
	})
}
