package fake

import (
	_ "embed"
	"html"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	// tokens tell the login they are of
	tokens    map[string]string
	accounts  map[string]*account
	expiry    string
	templates map[string]object
	profiles  map[string]object
	networks  map[string]object
	vms       map[string]object
	disks     map[string]object
	transfers map[string]object
	events    []Event
	cannotRun string
	// domains and diskProfiles are lists
	domains, diskProfiles []object
	// attachments are the disks of the VMs by the id of the disk
	attachments map[string]attachment
	// snapshots are the disks in a snapshot
	snapshots map[string]bool
}

type object = map[string]any

// Event is an external event the engine has.
type Event struct {
	Origin      string
	CustomID    int `json:"custom_id"`
	Severity    string
	Description string
	VM, Cluster struct{ ID string }
}

// account is a user who can sign in, "ovks@internal".
type account struct {
	password string
	// id is "" while the engine does not know the user
	id   string
	name string
	// system are the ids of the roles on the whole system, others the ones on an object
	system, others []string
}

const (
	// SuperUser is the id of the role that may do everything.
	SuperUser = "00000000-0000-0000-0000-000000000001"
	// UserRole is one without rights to administrate.
	UserRole = "00000000-0000-0000-0001-000000000001"
)

var roles = map[string]string{SuperUser: "SuperUser", UserRole: "UserRole", "def0000c-0000-0000-0000-def00000000c": "ReadOnlyAdmin"}

// NewEngine starts an engine that knows one user.
func NewEngine(t testing.TB) *Engine {
	e := &Engine{
		// never, as the engine tells it
		expiry: "9223372036854775807",
		tokens: map[string]string{}, accounts: map[string]*account{}, templates: map[string]object{}, profiles: map[string]object{},
		networks: map[string]object{}, vms: map[string]object{}, disks: map[string]object{}, transfers: map[string]object{},
		attachments: map[string]attachment{}, snapshots: map[string]bool{},
		domains: []object{{
			"id": TemplateDomain, "name": "templates", "type": "data", "available": strconv.Itoa(1 << 40), "storage": object{"type": "nfs"},
			"data_centers": object{"data_center": []object{{"id": DataCenter}}},
		}},
	}
	e.errorBody = func(operation string, status int, message string) any {
		if operation == "signIn" {
			return object{"error": "access_denied", "error_code": "access_denied", "error_description": message}
		}
		switch status {
		case http.StatusNotFound:
			return nil
		case http.StatusUnauthorized:
			return page("<html><head><title>Error</title></head><body>" + html.EscapeString(message) + "</body></html>")
		}
		return object{"reason": "Operation Failed", "detail": message}
	}
	e.AddAccount(Username, password, SuperUser)
	handlers := map[string]handler{
		"signIn": e.signIn,
		"getApi": func(r *request) (int, any) {
			return http.StatusOK, object{
				"product_info":       object{"version": object{"full_version": "4.5.6-1.el9"}},
				"authenticated_user": object{"id": e.caller(r.Request).id},
			}
		},
		"listUsers":           e.listUsers,
		"addUser":             e.addUser,
		"getUser":             e.getUser,
		"listUserRoles":       e.listUserRoles,
		"listUserPermissions": e.listUserPermissions,
		"listRoles":           e.listRoles,
		"addPermission":       e.addPermission,
		"addEvent":            e.addEvent,
		"listEvents":          e.listEvents,
		"listVms":             e.listVMs,
		"getVnicProfile":      one(e.profiles),
		"getNetwork":          one(e.networks),
	}
	e.imageHandlers(handlers)
	e.diskHandlers(handlers)
	e.start(t, "engine", api{contract: engineContract, signedIn: e.signedIn, handlers: handlers})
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
	user := e.accounts[r.FormValue("username")]
	if user == nil || r.FormValue("password") != user.password {
		// the engine refuses with 200 in some cases
		return http.StatusOK, failure{http.StatusOK, "Cannot authenticate user"}
	}
	token := uuid.NewString()
	e.tokens[token] = r.FormValue("username")
	return http.StatusOK, object{
		"access_token": token, "token_type": "bearer", "scope": r.FormValue("scope"), "exp": e.expiry,
	}
}

func (e *Engine) signedIn(operation string, r *http.Request) (int, string) {
	if operation == "signIn" || operation == "putImage" || operation == "imageOptions" {
		return 0, ""
	}
	if e.accepts(r) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if a := e.caller(r); a != nil && len(a.system)+len(a.others) == 0 {
			return http.StatusUnauthorized, "The user " + a.name + " with profile [internal] is not authorized to perform login"
		}
		return 0, ""
	}
	return http.StatusUnauthorized, "invalid_grant: The provided authorization grant for the auth code has expired."
}

// accepts tells whether a request has a token of the engine.
func (e *Engine) accepts(r *http.Request) bool {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.Header.Get("X-Auth-Token")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tokens[token] != ""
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
	id := e.add(e.networks, "networks", object{"name": network, "data_center": object{"id": DataCenter}})
	return e.add(e.profiles, "vnicprofiles", object{
		"name": name, "network": object{"id": id, "href": "/ovirt-engine/api/networks/" + id},
	})
}

// Launch adds a virtual machine; ovirt-autoscaling does it.
func (e *Engine) Launch(id, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vms[id] = object{"id": id, "href": "/ovirt-engine/api/vms/" + id, "name": name, "status": "up"}
	if e.cannotRun != "" {
		e.vms[id]["status"], e.vms[id]["waits"] = "down", true
	}
}

// nicOf is the id of the NIC of a virtual machine. It is the device of its port, not the id of the VM.
func nicOf(vm string) string { return uuid.NewSHA1(uuid.Nil, []byte(vm)).String() }

// listVMs knows the search by the beginning of the name.
func (e *Engine) listVMs(r *request) (int, any) {
	query := r.URL.Query()
	prefix, known := "", true
	if search := query.Get("search"); search != "" {
		name, asked := strings.CutPrefix(search, "name=")
		name, open := strings.CutSuffix(name, "*")
		prefix, known = name, asked && open
	}
	if !known {
		return fail(http.StatusBadRequest, "the fake engine does not know this search")
	}
	list := []object{}
	for id, vm := range e.vms {
		if name, _ := vm["name"].(string); !strings.HasPrefix(name, prefix) {
			continue
		}
		vm = maps.Clone(vm)
		vm["nics"] = object{"href": "/ovirt-engine/api/vms/" + id + "/nics"}
		if query.Get("follow") == "nics" {
			vm["nics"] = object{"nic": []object{{"id": nicOf(id)}}}
		}
		list = append(list, vm)
	}
	return http.StatusOK, listOf("vm", list)
}

// SetVMStatus changes the status of a virtual machine.
func (e *Engine) SetVMStatus(id, status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vms[id]["status"] = status
}

// Remove deletes a virtual machine and keeps the disks that were attached to it, as
// ovirt-autoscaling does.
func (e *Engine) Remove(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.vms, id)
	maps.DeleteFunc(e.attachments, func(_ string, a attachment) bool { return a.vm == id })
}

func (e *Engine) add(to map[string]object, kind string, o object) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := uuid.NewString()
	o["id"], o["href"] = id, "/ovirt-engine/api/"+kind+"/"+id
	to[id] = o
	return id
}

// SetTokenEnd makes the engine tell when its tokens end.
func (e *Engine) SetTokenEnd(at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expiry = strconv.FormatInt(at.UnixMilli(), 10)
}

// AddAccount adds a user the engine knows, with roles on the whole system.
func (e *Engine) AddAccount(login, password string, roles ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.accounts[login] = &account{password: password, id: uuid.NewString(), name: login + "-authz", system: roles}
}

// AddLogin adds a user who can sign in and whom the engine does not know yet, or changes the
// password: ovirt-aaa-jdbc-tool does that.
func (e *Engine) AddLogin(login, password string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.accounts[login] == nil {
		e.accounts[login] = &account{name: login + "-authz"}
	}
	e.accounts[login].password = password
}

// GrantOnObject gives a user a role on one object only.
func (e *Engine) GrantOnObject(login, role string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.accounts[login].others = append(e.accounts[login].others, role)
}

// caller is the user of a request, with the lock.
func (e *Engine) caller(r *http.Request) *account {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return e.accounts[e.tokens[token]]
}

func (e *Engine) known(id string) *account {
	for _, a := range e.accounts {
		if a.id == id {
			return a
		}
	}
	return nil
}

// administrator tells whether the caller may see the users.
func (e *Engine) administrator(r *request) bool {
	a := e.caller(r.Request)
	return slices.Contains(a.system, SuperUser)
}

func forbidden() (int, any) {
	return fail(http.StatusBadRequest, "query execution failed due to insufficient permissions.")
}

func (a *account) object() object { return object{"id": a.id, "user_name": a.name} }

func (e *Engine) listUsers(r *request) (int, any) {
	if !e.administrator(r) {
		return forbidden()
	}
	list := []object{}
	for _, a := range e.accounts {
		if a.id != "" {
			list = append(list, a.object())
		}
	}
	return http.StatusOK, listOf("user", list)
}

// listOf leaves the name out when there is nothing, as the engine does.
func listOf(name string, list []object) object {
	if len(list) == 0 {
		return object{}
	}
	return object{name: list}
}

func (e *Engine) addUser(r *request) (int, any) {
	if !e.administrator(r) {
		return forbidden()
	}
	body := decode[struct {
		Name string `json:"user_name"`
	}](r)
	for _, a := range e.accounts {
		if a.name == body.Name {
			if a.id == "" {
				a.id = uuid.NewString()
			}
			return http.StatusCreated, a.object()
		}
	}
	return fail(http.StatusBadRequest, "No such user in the directory")
}

func (e *Engine) user(r *request, answer func(*account) any) (int, any) {
	if !e.administrator(r) {
		return forbidden()
	}
	if a := e.known(r.PathValue("id")); a != nil {
		return http.StatusOK, answer(a)
	}
	return fail(http.StatusNotFound, "Entity not found")
}

func (e *Engine) getUser(r *request) (int, any) {
	return e.user(r, func(a *account) any { return a.object() })
}

func (e *Engine) listUserRoles(r *request) (int, any) {
	return e.user(r, func(a *account) any {
		list := []object{}
		for _, id := range a.system {
			list = append(list, object{"id": id, "name": roles[id]})
		}
		return listOf("role", list)
	})
}

func (e *Engine) listUserPermissions(r *request) (int, any) {
	return e.user(r, func(a *account) any {
		list := []object{}
		for _, id := range append(slices.Clone(a.system), a.others...) {
			list = append(list, object{"id": uuid.NewString(), "role": object{"id": id}})
		}
		return listOf("permission", list)
	})
}

func (e *Engine) listRoles(*request) (int, any) {
	list := []object{}
	for id, name := range roles {
		list = append(list, object{"id": id, "name": name})
	}
	return http.StatusOK, listOf("role", list)
}

func (e *Engine) addPermission(r *request) (int, any) {
	if !e.administrator(r) {
		return forbidden()
	}
	type ref struct {
		ID string `json:"id"`
	}
	body := decode[struct{ User, Role ref }](r)
	a := e.known(body.User.ID)
	if a == nil || roles[body.Role.ID] == "" {
		return fail(http.StatusNotFound, "Entity not found")
	}
	a.system = append(a.system, body.Role.ID)
	return http.StatusCreated, object{"id": uuid.NewString(), "role": object{"id": body.Role.ID}}
}

// addEvent does not ask whether the VM is there, as the engine.
func (e *Engine) addEvent(r *request) (int, any) {
	if !e.administrator(r) {
		return fail(http.StatusForbidden, "User is not authorized to perform this action.")
	}
	event := decode[Event](r)
	for _, had := range e.events {
		if had.Origin == event.Origin && had.CustomID == event.CustomID {
			return fail(http.StatusBadRequest, "[=Cannot add External Event. External Event with this custom id already exists.]")
		}
	}
	e.events = append(e.events, event)
	return http.StatusCreated, object{"id": strconv.Itoa(len(e.events))}
}

// CannotRun keeps new VMs down for a reason, until it is "".
func (e *Engine) CannotRun(reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cannotRun = reason
	for _, vm := range e.vms {
		if reason == "" && vm["waits"] != nil {
			vm["status"] = "up"
			delete(vm, "waits")
		}
	}
}

// Runs tells whether a VM is there and up.
func (e *Engine) Runs(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vms[id]["status"] == "up"
}

// runs tells whether a VM does not wait for a host.
func (e *Engine) runs(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vms[id]["waits"] == nil
}

// listEvents knows one question: why a VM was not started the last time.
func (e *Engine) listEvents(r *request) (int, any) {
	name, asked := strings.CutPrefix(r.URL.Query().Get("search"), "vm.name=")
	name, only := strings.CutSuffix(name, " and type=54 sortby time desc")
	if !asked || !only {
		return fail(http.StatusBadRequest, "the fake engine does not know this search")
	}
	for _, vm := range e.vms {
		if vm["name"] == name && vm["waits"] != nil {
			return http.StatusOK, listOf("event", []object{{
				"description": "Failed to run VM " + name + " due to a failed validation: [" + e.cannotRun + "] (User: autoscaling@internal).",
			}})
		}
	}
	return http.StatusOK, object{}
}

// Events returns the external events, in the order they came.
func (e *Engine) Events() []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}
