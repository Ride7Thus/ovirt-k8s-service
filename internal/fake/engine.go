package fake

import (
	_ "embed"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Username is the account the fakes accept.
	Username = "ovks@internal"
	password = "made-up-password"
)

// Password of Username.
var Password = secret.New(password)

//go:embed engine.yaml
var engineContract []byte

// Engine is the oVirt engine.
type Engine struct {
	server
	tokens    map[string]bool
	templates map[string]object
	profiles  map[string]object
	networks  map[string]object
	vms       map[string]object
}

type object = map[string]any

// NewEngine starts an engine that knows one user.
func NewEngine(t testing.TB) *Engine {
	e := &Engine{
		tokens: map[string]bool{}, templates: map[string]object{}, profiles: map[string]object{},
		networks: map[string]object{}, vms: map[string]object{},
	}
	e.errorBody = func(operation string, status int, message string) any {
		if operation == "signIn" {
			return object{"error": "access_denied", "error_code": "access_denied", "error_description": message}
		}
		if status == http.StatusNotFound {
			return nil
		}
		return object{"reason": "Operation Failed", "detail": message}
	}
	e.start(t, "engine", api{contract: engineContract, signedIn: e.signedIn, handlers: map[string]handler{
		"signIn": e.signIn,
		"getApi": func(*request) (int, any) {
			return http.StatusOK, object{"product_info": object{"version": object{"full_version": "4.5.6-1.el9"}}}
		},
		"getTemplate":    one(e.templates),
		"getVnicProfile": one(e.profiles),
		"getNetwork":     one(e.networks),
		"getVm":          one(e.vms),
	}})
	return e
}

func one(objects map[string]object) handler {
	return func(r *request) (int, any) {
		if o := objects[r.PathValue("id")]; o != nil {
			return http.StatusOK, o
		}
		return fail(http.StatusNotFound, "Entity not found")
	}
}

func (e *Engine) signIn(r *request) (int, any) {
	if r.FormValue("username") != Username || r.FormValue("password") != password {
		// the engine refuses with 200 in some cases
		return http.StatusOK, failure{http.StatusOK, "Cannot authenticate user"}
	}
	token := uuid.NewString()
	e.tokens[token] = true
	return http.StatusOK, object{
		"access_token": token, "token_type": "bearer", "scope": r.FormValue("scope"), "exp": "9223372036854775807",
	}
}

func (e *Engine) signedIn(operation string, r *http.Request) (int, string) {
	if operation == "signIn" || e.accepts(r) {
		return 0, ""
	}
	return http.StatusUnauthorized, "The access token is not valid"
}

// accepts tells whether a request has a token of the engine.
func (e *Engine) accepts(r *http.Request) bool {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.Header.Get("X-Auth-Token")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tokens[token]
}

// ExpireTokens ends all tokens.
func (e *Engine) ExpireTokens() {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.tokens)
}

// AddTemplate adds a template and returns its id.
func (e *Engine) AddTemplate(name string) string {
	return e.add(e.templates, "templates", object{"name": name, "status": "ok"})
}

// AddVnicProfile adds a vNIC profile of a network with this name and returns its id.
func (e *Engine) AddVnicProfile(name, network string) string {
	id := e.add(e.networks, "networks", object{"name": network})
	return e.add(e.profiles, "vnicprofiles", object{
		"name": name, "network": object{"id": id, "href": "/ovirt-engine/api/networks/" + id},
	})
}

// Launch adds a virtual machine; ovirt-autoscaling does it.
func (e *Engine) Launch(id, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vms[id] = object{"id": id, "href": "/ovirt-engine/api/vms/" + id, "name": name, "status": "up"}
}

// SetVMStatus changes the status of a virtual machine.
func (e *Engine) SetVMStatus(id, status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vms[id]["status"] = status
}

// Remove deletes a virtual machine.
func (e *Engine) Remove(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.vms, id)
}

func (e *Engine) add(to map[string]object, kind string, o object) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := uuid.NewString()
	o["id"], o["href"] = id, "/ovirt-engine/api/"+kind+"/"+id
	to[id] = o
	return id
}
