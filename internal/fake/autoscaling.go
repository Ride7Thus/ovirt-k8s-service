package fake

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/contracts"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
)

const (
	launching   = "autoscaling:EC2_INSTANCE_LAUNCHING"
	terminating = "autoscaling:EC2_INSTANCE_TERMINATING"

	resultAbandon = "ABANDON"

	// the time an action can be extended to
	globalTimeout = 48 * time.Hour
)

// Autoscaling is ovirt-autoscaling. Its controller works when Pass is called. The virtual
// machines are entries of a list only: they start at once, and a test plays their nodes.
type Autoscaling struct {
	server
	// Profile is the id of the only cluster configuration profile
	Profile uuid.UUID
	// CPUMax and RAMMax are its limits for a group
	CPUMax, RAMMax int

	engine  *Engine
	ovn     *OVN
	version string
	// ahead is how far the clock of the service was moved
	ahead time.Duration

	templates   []*launchTemplate
	targets     []*target
	groups      []*autoscaling.Group
	hooks       []*autoscaling.LifecycleHook
	attachments []*autoscaling.LoadBalancerAttachment
	refreshes   []*autoscaling.InstanceRefresh
	instances   []*instance
	activities  []autoscaling.Activity
	// fault is what the engine says to a new VM
	fault    string
	launched int
	messages []message
}

type launchTemplate struct {
	autoscaling.LaunchTemplate
	versions []autoscaling.LaunchTemplateVersion
}

type target struct {
	autoscaling.NotificationTarget
	secret string
}

type instance struct {
	autoscaling.Instance
	name    string
	address string
	token   string
	actions []*action
	// force: without hooks
	force bool
}

type action struct {
	autoscaling.LifecycleAction
	token   string
	timeout time.Duration
	// byDefault is the result when the time is over
	byDefault string
	// own: no target, so the instance completes it itself
	own bool
}

// message is a notification on its way.
type message struct {
	target uuid.UUID
	event  string
	body   object
}

// NewAutoscaling starts the service. It accepts the tokens of the engine and looks for the pools
// in the provider.
func NewAutoscaling(t testing.TB, engine *Engine, ovn *OVN) *Autoscaling {
	a := &Autoscaling{Profile: uuid.New(), CPUMax: 256, RAMMax: 1024, engine: engine, ovn: ovn, version: "2.4.0"}
	a.errorBody = func(_ string, status int, message string) any {
		body := object{"detail": message}
		if status == http.StatusForbidden && strings.Contains(message, " is managed by ") {
			body["code"] = "managed"
		}
		return body
	}
	a.start(t, "autoscaling", api{
		contract: contracts.Autoscaling, zoneless: []string{"created_at", "updated_at"}, signedIn: a.signedIn, after: a.deliver,
		handlers: map[string]handler{
			"get_info":            a.getInfo,
			"get_cluster_profile": a.getClusterProfile,

			"list_launch_templates":          a.listLaunchTemplates,
			"create_launch_template":         a.createLaunchTemplate,
			"update_launch_template":         a.guarded(a.updateLaunchTemplate),
			"delete_launch_template":         a.guarded(a.deleteLaunchTemplate),
			"list_launch_template_versions":  a.listLaunchTemplateVersions,
			"create_launch_template_version": a.guarded(a.createLaunchTemplateVersion),

			"list_notification_targets":  a.listNotificationTargets,
			"create_notification_target": a.createNotificationTarget,
			"update_notification_target": a.guarded(a.updateNotificationTarget),

			"list_groups":          func(*request) (int, any) { return http.StatusOK, filled(a.groups) },
			"create_group":         a.createGroup,
			"get_group":            a.getGroup,
			"update_group":         a.guarded(a.updateGroup),
			"delete_group":         a.guarded(a.deleteGroup),
			"set_desired_capacity": a.guarded(a.setDesiredCapacity),
			"suspend_processes":    a.guarded(a.suspendProcesses),
			"list_group_instances": a.listGroupInstances,
			"list_activities":      a.listActivities,

			"start_instance_refresh":  a.guarded(a.startInstanceRefresh),
			"list_instance_refreshes": a.listInstanceRefreshes,

			"list_lifecycle_hooks":  a.listLifecycleHooks,
			"create_lifecycle_hook": a.guarded(a.createLifecycleHook),
			"list_load_balancers":   a.listLoadBalancers,
			"attach_load_balancer":  a.guarded(a.attachLoadBalancer),

			"get_instance":                               a.getInstance,
			"delete_instance":                            a.deleteInstance,
			"get_instance_metadata":                      a.getInstanceMetadata,
			"list_instance_lifecycle_actions":            a.listLifecycleActions,
			"complete_instance_lifecycle_action":         a.completeLifecycleAction,
			"record_instance_lifecycle_action_heartbeat": a.heartbeat,
		},
	})
	return a
}

// operator is the one of a request: its user manages the object from now on.
func (a *Autoscaling) operator(r *request, given *autoscaling.OperatorInput) *autoscaling.Operator {
	if given == nil {
		return nil
	}
	a.engine.mu.Lock()
	defer a.engine.mu.Unlock()
	who := a.engine.caller(r.Request)
	return &autoscaling.Operator{Name: given.Name, URL: given.URL, WebadminPlace: given.WebadminPlace, UserID: who.id, UserName: who.name}
}

// guarded lets only the user who manages an object change it.
func (a *Autoscaling) guarded(next handler) handler {
	return func(r *request) (int, any) {
		var is *autoscaling.Operator
		kind, name := "", ""
		if id, err := uuid.Parse(r.PathValue("group_id")); err == nil {
			if g := find(a.groups, func(g *autoscaling.Group) bool { return g.ID == id }); g != nil {
				is, kind, name = g.Operator, "Group", g.Name
			}
		}
		if id, err := uuid.Parse(r.PathValue("launch_template_id")); err == nil {
			if t := a.template(id); t != nil {
				is, kind, name = t.Operator, "Launch template", t.Name
			}
		}
		if id, err := uuid.Parse(r.PathValue("target_id")); err == nil {
			if t := find(a.targets, func(t *target) bool { return t.ID == id }); t != nil {
				is, kind, name = t.Operator, "Notification target", t.Name
			}
		}
		if is != nil {
			if who := a.operator(r, &autoscaling.OperatorInput{}); who.UserID != is.UserID {
				return fail(http.StatusForbidden, "%s %s is managed by %s: only its user %s may change it", kind, name, is.Name, is.UserName)
			}
		}
		return next(r)
	}
}

// Release makes nobody manage the groups, launch templates and notification targets, as the administrator may.
func (a *Autoscaling) Release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.groups {
		g.Operator = nil
	}
	for _, t := range a.templates {
		t.Operator = nil
	}
	for _, t := range a.targets {
		t.Operator = nil
	}
}

// Managed tells the pages of what is managed, by the kinds and names.
func (a *Autoscaling) Managed() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	pages := map[string]string{}
	add := func(name string, is *autoscaling.Operator) {
		if is != nil {
			pages[name] = is.Name + " " + deref(is.URL)
		}
	}
	for _, g := range a.groups {
		add("group "+g.Name, g.Operator)
	}
	for _, t := range a.templates {
		add("launch template "+t.Name, t.Operator)
	}
	for _, t := range a.targets {
		add("notification target", t.Operator)
	}
	return pages
}

// SetVersion makes the service tell another version.
func (a *Autoscaling) SetVersion(version string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.version = version
}

// Advance moves the clock of the service.
func (a *Autoscaling) Advance(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ahead += d
}

func (a *Autoscaling) now() time.Time { return time.Now().Add(a.ahead).UTC() }

// databaseTime is created_at or updated_at, on the clock of a database that is not in UTC.
func databaseTime(at time.Time) autoscaling.Time {
	return autoscaling.Time{Time: at.Add(-5 * time.Hour)}
}

func (a *Autoscaling) databaseNow() autoscaling.Time { return databaseTime(a.now()) }

func (a *Autoscaling) signedIn(operation string, r *http.Request) (int, string) {
	switch {
	case a.engine.accepts(r):
		return 0, ""
	case operation == "get_instance_metadata" || operation == "complete_instance_lifecycle_action" ||
		operation == "record_instance_lifecycle_action_heartbeat":
		token := r.Header.Get("X-Auth-Token")
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, i := range a.instances {
			if token != "" && i.token == token {
				if i.InstanceID.String() == strings.ToLower(r.PathValue("vm_id")) {
					return 0, ""
				}
				return http.StatusForbidden, "The token is the one of another instance"
			}
		}
	}
	return http.StatusUnauthorized, "The token is not valid"
}

// filled is for lists: they are never null.
func filled[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// find returns the first element that fits, or nil.
func find[T any](list []*T, fits func(*T) bool) *T {
	if i := slices.IndexFunc(list, fits); i >= 0 {
		return list[i]
	}
	return nil
}

func idOf(r *request, param string) uuid.UUID { return uuid.MustParse(r.PathValue(param)) }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// clone copies what the pointers of a value lead to as well: json.Unmarshal writes through them.
func clone[T any](value T) T {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var copied T
	if err := json.Unmarshal(encoded, &copied); err != nil {
		panic(err)
	}
	return copied
}

// set changes a field when the request has it.
func set[T any](field *T, value *T) {
	if value != nil {
		*field = *value
	}
}

func (a *Autoscaling) getInfo(*request) (int, any) {
	return http.StatusOK, autoscaling.Info{
		AuthPlugin: "engine", Controller: autoscaling.ControllerInfo{Healthy: true, Leader: true},
		MetricsSource: autoscaling.InfoMetricsSourceDwh, MinEvaluationPeriod: 60, Version: a.version,
	}
}

// ---- Launch templates

func (a *Autoscaling) template(id uuid.UUID) *launchTemplate {
	return find(a.templates, func(t *launchTemplate) bool { return t.ID == id })
}

func (a *Autoscaling) listLaunchTemplates(*request) (int, any) {
	list := []autoscaling.LaunchTemplate{}
	for _, t := range a.templates {
		list = append(list, t.LaunchTemplate)
	}
	return http.StatusOK, list
}

func (a *Autoscaling) createLaunchTemplate(r *request) (int, any) {
	body := decode[autoscaling.LaunchTemplateCreate](r)
	if find(a.templates, func(t *launchTemplate) bool { return t.Name == body.Name }) != nil {
		return fail(http.StatusConflict, "A launch template named %s exists already", body.Name)
	}
	t := &launchTemplate{LaunchTemplate: autoscaling.LaunchTemplate{
		ID: uuid.New(), Name: body.Name, Description: body.Description, DefaultVersion: 1, Operator: a.operator(r, body.Operator),
		CreatedAt: a.databaseNow(), UpdatedAt: a.databaseNow(),
	}}
	if status, answer := a.addVersion(t, body.Version, uuid.Nil); status != http.StatusCreated {
		return status, answer
	}
	a.templates = append(a.templates, t)
	return http.StatusCreated, t.LaunchTemplate
}

func (a *Autoscaling) updateLaunchTemplate(r *request) (int, any) {
	t := a.template(idOf(r, "launch_template_id"))
	if t == nil {
		return fail(http.StatusNotFound, "Launch template not found")
	}
	body := decode[autoscaling.LaunchTemplateUpdate](r)
	set(&t.Name, body.Name)
	if body.Operator != nil {
		t.Operator = a.operator(r, body.Operator)
	}
	t.UpdatedAt = a.databaseNow()
	return http.StatusOK, t.LaunchTemplate
}

// addVersion adds a version with the fields of data. Those a request leaves out come from the
// version source.
func (a *Autoscaling) addVersion(t *launchTemplate, data any, source uuid.UUID) (int, any) {
	version := autoscaling.LaunchTemplateVersion{}
	if i := slices.IndexFunc(t.versions, func(v autoscaling.LaunchTemplateVersion) bool { return v.ID == source }); i >= 0 {
		version = clone(t.versions[i])
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	var given object
	_ = json.Unmarshal(encoded, &given)
	for name, value := range given {
		if value == nil {
			delete(given, name)
		}
	}
	encoded, _ = json.Marshal(given)
	if err := json.Unmarshal(encoded, &version); err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	if !a.engine.hasTemplate(version.TemplateID.String()) {
		return fail(http.StatusUnprocessableEntity, "Not found in the engine: template %s", version.TemplateID)
	}
	version.ID, version.LaunchTemplateID, version.CreatedAt = uuid.New(), t.ID, a.databaseNow()
	version.VersionNumber = len(t.versions) + 1
	t.versions = append(t.versions, version)
	t.LatestVersion = version.VersionNumber
	return http.StatusCreated, version
}

func (e *Engine) hasTemplate(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.templates[id] != nil
}

func (a *Autoscaling) deleteLaunchTemplate(r *request) (int, any) {
	id := idOf(r, "launch_template_id")
	if a.template(id) == nil {
		return fail(http.StatusNotFound, "Launch template not found")
	}
	if g := find(a.groups, func(g *autoscaling.Group) bool { return g.LaunchTemplateID == id }); g != nil {
		return fail(http.StatusConflict, "The launch template is used by autoscaling group(s): %s", g.Name)
	}
	a.templates = slices.DeleteFunc(a.templates, func(t *launchTemplate) bool { return t.ID == id })
	return http.StatusNoContent, nil
}

func (a *Autoscaling) listLaunchTemplateVersions(r *request) (int, any) {
	t := a.template(idOf(r, "launch_template_id"))
	if t == nil {
		return fail(http.StatusNotFound, "Launch template not found")
	}
	return http.StatusOK, filled(t.versions)
}

func (a *Autoscaling) createLaunchTemplateVersion(r *request) (int, any) {
	t := a.template(idOf(r, "launch_template_id"))
	if t == nil {
		return fail(http.StatusNotFound, "Launch template not found")
	}
	body := decode[autoscaling.LaunchTemplateVersionCreate](r)
	source := uuid.Nil
	if n := deref(body.SourceVersion); n > 0 {
		if n > len(t.versions) {
			return fail(http.StatusUnprocessableEntity, "Launch template %s has no version %d", t.Name, n)
		}
		source = t.versions[n-1].ID
	}
	return a.addVersion(t, body, source)
}

// ---- Notification targets

func (a *Autoscaling) listNotificationTargets(*request) (int, any) {
	list := []autoscaling.NotificationTarget{}
	for _, t := range a.targets {
		list = append(list, t.NotificationTarget)
	}
	return http.StatusOK, list
}

func (a *Autoscaling) createNotificationTarget(r *request) (int, any) {
	body := decode[autoscaling.NotificationTargetCreate](r)
	if find(a.targets, func(t *target) bool { return t.Name == body.Name }) != nil {
		return fail(http.StatusConflict, "A notification target named %s exists already", body.Name)
	}
	t := &target{secret: deref(body.Secret), NotificationTarget: autoscaling.NotificationTarget{
		ID: uuid.New(), Name: body.Name, Type: autoscaling.NotificationTargetType(body.Type), URL: body.URL,
		CaFile: body.CaFile, VerifyTLS: body.VerifyTLS, SecretSet: deref(body.Secret) != "", Operator: a.operator(r, body.Operator),
		CreatedAt: a.databaseNow(), UpdatedAt: a.databaseNow(),
	}}
	a.targets = append(a.targets, t)
	a.test(t.ID, object{"NotificationTargetName": t.Name})
	return http.StatusCreated, t.NotificationTarget
}

func (a *Autoscaling) updateNotificationTarget(r *request) (int, any) {
	id := idOf(r, "target_id")
	t := find(a.targets, func(t *target) bool { return t.ID == id })
	if t == nil {
		return fail(http.StatusNotFound, "Notification target not found")
	}
	body := decode[autoscaling.NotificationTargetUpdate](r)
	set(&t.Name, body.Name)
	if body.URL != nil {
		t.URL = body.URL
	}
	if body.CaFile != nil {
		t.CaFile = body.CaFile
	}
	if body.Operator != nil {
		t.Operator = a.operator(r, body.Operator)
	}
	if body.Secret != nil {
		t.secret, t.SecretSet = *body.Secret, *body.Secret != ""
	}
	t.UpdatedAt = a.databaseNow()
	return http.StatusOK, t.NotificationTarget
}

// ---- Groups

func (a *Autoscaling) getClusterProfile(r *request) (int, any) {
	if idOf(r, "profile_id") != a.Profile {
		return fail(http.StatusNotFound, "Cluster profile not found")
	}
	return http.StatusOK, a.profile()
}

func (a *Autoscaling) profile() autoscaling.ClusterProfile {
	return autoscaling.ClusterProfile{ID: a.Profile, CPUMax: a.CPUMax, RAMMax: a.RAMMax, CreatedAt: a.databaseNow(), UpdatedAt: a.databaseNow()}
}

// clamp lowers the size of a group to what the profile allows, as the service does: without a word.
func (a *Autoscaling) clamp(g *autoscaling.Group) {
	t := a.template(g.LaunchTemplateID)
	if t == nil {
		return
	}
	if v := t.versions[len(t.versions)-1]; v.CPU != nil && v.MemoryGb != nil {
		g.DesiredCapacity = min(g.DesiredCapacity, a.CPUMax / *v.CPU, a.RAMMax / *v.MemoryGb)
	}
}

func (a *Autoscaling) group(r *request) *autoscaling.Group {
	id := idOf(r, "group_id")
	return find(a.groups, func(g *autoscaling.Group) bool { return g.ID == id })
}

func (a *Autoscaling) createGroup(r *request) (int, any) {
	body := decode[autoscaling.GroupCreate](r)
	g := &autoscaling.Group{}
	if err := json.Unmarshal(r.body, g); err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	if body.ClusterConfigurationProfileID != a.Profile {
		return fail(http.StatusUnprocessableEntity, "Cluster profile %s does not exist", body.ClusterConfigurationProfileID)
	}
	if status, answer := a.checkGroup(g); status != 0 {
		return status, answer
	}
	if g.SuspendedProcesses == nil {
		g.SuspendedProcesses = &[]autoscaling.SuspendedProcess{}
	}
	for i := range *g.SuspendedProcesses {
		(*g.SuspendedProcesses)[i].SuspendedAt = a.now()
	}
	marked := false
	g.Operator = a.operator(r, body.Operator)
	g.ID, g.CreatedAt, g.UpdatedAt, g.MarkedForDeletion = uuid.New(), a.databaseNow(), a.databaseNow(), &marked
	a.groups = append(a.groups, g)
	return http.StatusCreated, g
}

func (a *Autoscaling) checkGroup(g *autoscaling.Group) (int, any) {
	if g.MinSize > g.MaxSize || g.DesiredCapacity < g.MinSize || g.DesiredCapacity > g.MaxSize {
		return fail(http.StatusUnprocessableEntity, "desired_capacity %d is outside [min_size %d, max_size %d]",
			g.DesiredCapacity, g.MinSize, g.MaxSize)
	}
	if a.template(g.LaunchTemplateID) == nil {
		return fail(http.StatusUnprocessableEntity, "Launch template %s does not exist", g.LaunchTemplateID)
	}
	if other := find(a.groups, func(o *autoscaling.Group) bool { return o.Name == g.Name && o.ID != g.ID }); other != nil {
		ending := ""
		if deref(other.MarkedForDeletion) {
			ending = " (being deleted)"
		}
		return fail(http.StatusConflict, "An autoscaling group named %s exists%s", g.Name, ending)
	}
	for _, nic := range deref(g.NetworkInterfaces) {
		name := a.engine.networkName(nic.NetworkID.String())
		if name == "" {
			return fail(http.StatusUnprocessableEntity, "%s: network %s does not exist", nic.Nic, nic.NetworkID)
		}
		if nic.SecurityGroupIds == nil {
			continue
		}
		if reason := a.ovn.refuses(name, *nic.SecurityGroupIds); reason != "" {
			return fail(http.StatusUnprocessableEntity, "%s: %s", nic.Nic, reason)
		}
	}
	return 0, nil
}

func (e *Engine) networkName(id string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	name, _ := e.networks[id]["name"].(string)
	return name
}

func (a *Autoscaling) getGroup(r *request) (int, any) {
	if g := a.group(r); g != nil {
		return http.StatusOK, g
	}
	return fail(http.StatusNotFound, "Group not found")
}

func (a *Autoscaling) updateGroup(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	changed := clone(*g)
	if err := json.Unmarshal(r.body, &changed); err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	if status, answer := a.checkGroup(&changed); status != 0 {
		return status, answer
	}
	if body := decode[autoscaling.GroupUpdate](r); body.Operator != nil {
		changed.Operator = a.operator(r, body.Operator)
	}
	changed.UpdatedAt = a.databaseNow()
	*g = changed
	return http.StatusOK, g
}

func (a *Autoscaling) deleteGroup(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	marked := true
	g.MarkedForDeletion = &marked
	return http.StatusAccepted, g
}

func (a *Autoscaling) setDesiredCapacity(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	if deref(g.MarkedForDeletion) {
		return fail(http.StatusConflict, "The group is being deleted")
	}
	changed := *g
	changed.DesiredCapacity = decode[autoscaling.DesiredCapacity](r).DesiredCapacity
	if status, answer := a.checkGroup(&changed); status != 0 {
		return status, answer
	}
	*g = changed
	return http.StatusOK, g
}

func (a *Autoscaling) suspendProcesses(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	body := decode[autoscaling.SuspendProcesses](r)
	for _, process := range deref(body.Processes) {
		*g.SuspendedProcesses = append(*g.SuspendedProcesses, autoscaling.SuspendedProcess{
			Process: autoscaling.SuspendedProcessProcess(process), Reason: body.Reason, SuspendedAt: a.now(),
		})
	}
	return http.StatusOK, g
}

// Resume ends the suspensions of a group, as a user may.
func (a *Autoscaling) Resume(group string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.groups {
		if g.Name == group {
			g.SuspendedProcesses = &[]autoscaling.SuspendedProcess{}
		}
	}
}

// Suspended tells whether a group does not replace its unhealthy instances.
func (a *Autoscaling) Suspended(group string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	g := find(a.groups, func(g *autoscaling.Group) bool { return g.Name == group })
	return g != nil && len(deref(g.SuspendedProcesses)) > 0
}

func (a *Autoscaling) listActivities(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil {
		limit = 100
	}
	list := []autoscaling.Activity{}
	for _, x := range slices.Backward(a.activities) {
		if x.AutoscalingGroupID == g.ID && len(list) < limit {
			list = append(list, x)
		}
	}
	return http.StatusOK, list
}

// Refuse lets the engine refuse all new VMs, until fault is "".
func (a *Autoscaling) Refuse(fault string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fault = fault
}

// started writes down how the start of a VM ended.
func (a *Autoscaling) started(g *autoscaling.Group, fault string) {
	x := autoscaling.Activity{
		ID: uuid.New(), AutoscalingGroupID: g.ID, Activity: autoscaling.ActivityActivityLaunch,
		Description: "Launching a new VM", Status: autoscaling.ActivityStatusInProgress, StartedAt: a.now(),
	}
	if fault != "" {
		message := `Fault reason is "Operation Failed". Fault detail is "` + fault + `". HTTP response code is 409.`
		x.Status, x.StatusMessage = autoscaling.ActivityStatusFailed, &message
	}
	a.activities = append(a.activities, x)
}

func (a *Autoscaling) listGroupInstances(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	list := []autoscaling.Instance{}
	for _, i := range a.of(g) {
		list = append(list, i.Instance)
	}
	return http.StatusOK, list
}

func (a *Autoscaling) refreshesOf(group uuid.UUID) []*autoscaling.InstanceRefresh {
	list := []*autoscaling.InstanceRefresh{}
	for _, r := range slices.Backward(a.refreshes) {
		if r.AutoscalingGroupID == group {
			list = append(list, r)
		}
	}
	return list
}

func (a *Autoscaling) activeRefresh(group uuid.UUID) *autoscaling.InstanceRefresh {
	return find(a.refreshesOf(group), func(r *autoscaling.InstanceRefresh) bool {
		return r.Status == autoscaling.InstanceRefreshStatusInProgress
	})
}

func (a *Autoscaling) startInstanceRefresh(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	if deref(g.MarkedForDeletion) || a.activeRefresh(g.ID) != nil {
		return fail(http.StatusConflict, "The group is being deleted or has an active instance refresh")
	}
	warmup := deref(g.HealthCheckGracePeriod)
	if asked := decode[autoscaling.InstanceRefreshCreate](r).Preferences; asked != nil && asked.InstanceWarmup != nil {
		warmup = *asked.InstanceWarmup
	}
	refresh := &autoscaling.InstanceRefresh{
		ID: uuid.New(), AutoscalingGroupID: g.ID, Status: autoscaling.InstanceRefreshStatusInProgress,
		Preferences: autoscaling.RefreshPreferencesResponse{
			MinHealthyPercentage: 90, MaxHealthyPercentage: 110, SkipMatching: true, ScaleInProtectedInstances: "Ignore",
			InstanceWarmup: warmup,
		},
		CreatedAt: a.databaseNow(), UpdatedAt: a.databaseNow(),
	}
	a.refreshes = append(a.refreshes, refresh)
	return http.StatusCreated, refresh
}

func (a *Autoscaling) listInstanceRefreshes(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	return http.StatusOK, a.refreshesOf(g.ID)
}

// refresh replaces one outdated instance at a time.
func (a *Autoscaling) refresh(g *autoscaling.Group) {
	active, t := a.activeRefresh(g.ID), a.template(g.LaunchTemplateID)
	if active == nil || t == nil {
		return
	}
	var outdated *instance
	for _, i := range a.of(g) {
		if i.state() != "InService" {
			return
		}
		if deref(i.LaunchTemplateVersion) != t.LatestVersion {
			outdated = i
		}
	}
	if outdated != nil {
		a.terminate(g, outdated)
		return
	}
	active.Status, active.UpdatedAt = autoscaling.InstanceRefreshStatusSuccessful, a.databaseNow()
}

// FailRefreshes ends the active instance refreshes.
func (a *Autoscaling) FailRefreshes(reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.refreshes {
		if r.Status == autoscaling.InstanceRefreshStatusInProgress {
			r.Status, r.StatusReason, r.UpdatedAt = autoscaling.InstanceRefreshStatusFailed, &reason, a.databaseNow()
		}
	}
}

// ---- Hooks and load balancers

func (a *Autoscaling) hooksOf(group uuid.UUID) []*autoscaling.LifecycleHook {
	list := []*autoscaling.LifecycleHook{}
	for _, h := range a.hooks {
		if h.AutoscalingGroupID == group {
			list = append(list, h)
		}
	}
	return list
}

func (a *Autoscaling) listLifecycleHooks(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	return http.StatusOK, a.hooksOf(g.ID)
}

func (a *Autoscaling) createLifecycleHook(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	body := decode[autoscaling.LifecycleHookCreate](r)
	if body.NotificationTargetID != nil &&
		find(a.targets, func(t *target) bool { return t.ID == *body.NotificationTargetID }) == nil {
		return fail(http.StatusUnprocessableEntity, "Notification target %s does not exist", *body.NotificationTargetID)
	}
	for _, h := range a.hooksOf(g.ID) {
		if h.Name == body.Name {
			return fail(http.StatusConflict, "The group has a lifecycle hook %s already", body.Name)
		}
	}
	h := &autoscaling.LifecycleHook{}
	if err := json.Unmarshal(r.body, h); err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	h.ID, h.AutoscalingGroupID, h.CreatedAt, h.UpdatedAt = uuid.New(), g.ID, a.databaseNow(), a.databaseNow()
	a.hooks = append(a.hooks, h)
	if h.NotificationTargetID != nil {
		a.test(*h.NotificationTargetID, object{
			"AutoScalingGroupName": g.Name, "AutoScalingGroupId": g.ID, "LifecycleHookName": h.Name,
		})
	}
	return http.StatusCreated, h
}

func (a *Autoscaling) attachmentsOf(g *autoscaling.Group) []*autoscaling.LoadBalancerAttachment {
	list := []*autoscaling.LoadBalancerAttachment{}
	for _, l := range a.attachments {
		if l.AutoscalingGroupID == g.ID {
			members := map[string]int{}
			for _, i := range a.of(g) {
				if i.state() == "InService" {
					members["InService"]++
				}
			}
			l.Members = &members
			list = append(list, l)
		}
	}
	return list
}

func (a *Autoscaling) listLoadBalancers(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	return http.StatusOK, a.attachmentsOf(g)
}

func (a *Autoscaling) attachLoadBalancer(r *request) (int, any) {
	g := a.group(r)
	if g == nil {
		return fail(http.StatusNotFound, "Group not found")
	}
	if deref(g.MarkedForDeletion) {
		return fail(http.StatusConflict, "The group is being deleted")
	}
	body := decode[autoscaling.LoadBalancerAttachmentCreate](r)
	balancer, found := a.ovn.hasPool(body.PoolID.String())
	if !found {
		return fail(http.StatusUnprocessableEntity, "Pool %s does not exist", body.PoolID)
	}
	for _, l := range a.attachmentsOf(g) {
		if l.PoolID == body.PoolID && l.ProtocolPort == body.ProtocolPort {
			return fail(http.StatusConflict, "The pool is attached to the group with this port already")
		}
	}
	l := &autoscaling.LoadBalancerAttachment{
		ID: uuid.New(), AutoscalingGroupID: g.ID, PoolID: body.PoolID, ProtocolPort: body.ProtocolPort,
		SubnetID: body.SubnetID, DeregistrationDelay: deref(body.DeregistrationDelay),
		State: autoscaling.LoadBalancerAttachmentStateAdded, CreatedAt: a.databaseNow(), UpdatedAt: a.databaseNow(),
	}
	if balancer != nil {
		id := uuid.MustParse(*balancer)
		l.LoadbalancerID = &id
	}
	a.attachments = append(a.attachments, l)
	return http.StatusCreated, l
}

// ---- Instances

func (i *instance) state() string { return string(deref(i.LifecycleState)) }

func (i *instance) enter(state, status string, now time.Time) {
	s := autoscaling.InstanceLifecycleState(state)
	i.LifecycleState, i.Status, i.UpdatedAt = &s, status, databaseTime(now)
}

// of returns the instances of a group.
func (a *Autoscaling) of(g *autoscaling.Group) []*instance {
	var list []*instance
	for _, i := range a.instances {
		if deref(i.AutoscalingGroupID) == g.ID {
			list = append(list, i)
		}
	}
	return list
}

func (a *Autoscaling) instance(r *request) *instance {
	id := idOf(r, "vm_id")
	return find(a.instances, func(i *instance) bool { return i.InstanceID == id })
}

func (a *Autoscaling) getInstance(r *request) (int, any) {
	if i := a.instance(r); i != nil {
		return http.StatusOK, i.Instance
	}
	return fail(http.StatusNotFound, "Instance not found")
}

func (a *Autoscaling) deleteInstance(r *request) (int, any) {
	i := a.instance(r)
	if i == nil {
		return fail(http.StatusNotFound, "Instance not found")
	}
	query := r.URL.Query()
	g := find(a.groups, func(g *autoscaling.Group) bool { return g.ID == deref(i.AutoscalingGroupID) })
	if query.Get("decrement_desired_capacity") == "true" && i.TerminationRequested == nil {
		if g.DesiredCapacity <= g.MinSize {
			return fail(http.StatusConflict, "desired_capacity is min_size already")
		}
		g.DesiredCapacity--
	}
	how := autoscaling.InstanceTerminationRequested("drain")
	if query.Get("force") == "true" {
		how, i.force = "immediate", true
	}
	i.TerminationRequested = &how
	return http.StatusAccepted, i.Instance
}

func (a *Autoscaling) getInstanceMetadata(r *request) (int, any) {
	i := a.instance(r)
	if i == nil {
		return fail(http.StatusNotFound, "Instance not found")
	}
	g := find(a.groups, func(g *autoscaling.Group) bool { return g.ID == deref(i.AutoscalingGroupID) })
	heading := "InService"
	if strings.HasPrefix(i.state(), "Terminating") {
		heading = "Terminated"
	}
	actions := []object{}
	for _, action := range i.actions {
		if action.Result == nil {
			actions = append(actions, object{
				"id": action.LifecycleHookID, "lifecycle-hook-name": action.LifecycleHookName,
				"lifecycle-transition": action.Transition, "expires-at": action.ExpiresAt.Format(time.RFC3339),
				"for-instance": action.own,
			})
		}
	}
	return http.StatusOK, object{
		"autoscaling": object{"group-name": g.Name, "target-lifecycle-state": heading},
		"tags":        a.tags(g),
		"lifecycle":   object{"vm-id": i.InstanceID, "instance-token": i.token, "api-url": a.URL, "actions": actions},
	}
}

func (a *Autoscaling) tags(g *autoscaling.Group) map[string]string {
	tags := map[string]string{}
	if t := a.template(g.LaunchTemplateID); t != nil {
		for name, value := range deref(t.versions[len(t.versions)-1].Tags) {
			tags[name] = value
		}
	}
	for name, value := range deref(g.Tags) {
		tags[name] = value
	}
	return tags
}

func (a *Autoscaling) listLifecycleActions(r *request) (int, any) {
	i := a.instance(r)
	if i == nil {
		return fail(http.StatusNotFound, "Instance not found")
	}
	list := []autoscaling.LifecycleAction{}
	for _, action := range i.actions {
		list = append(list, action.LifecycleAction)
	}
	return http.StatusOK, list
}

func (a *Autoscaling) completeLifecycleAction(r *request) (int, any) {
	body := decode[autoscaling.InstanceLifecycleActionResult](r)
	open, status, answer := a.open(r, body.LifecycleHookName)
	if open == nil {
		return status, answer
	}
	open.complete(string(body.Result), "api", a.now())
	return http.StatusOK, open.LifecycleAction
}

// open returns the action an instance waits for, or the answer why there is none.
func (a *Autoscaling) open(r *request, hook *string) (*action, int, any) {
	var open []*action
	if i := a.instance(r); i != nil {
		for _, action := range i.actions {
			if action.Result == nil && (hook == nil || *hook == action.LifecycleHookName) {
				open = append(open, action)
			}
		}
	}
	switch len(open) {
	case 0:
		status, answer := fail(http.StatusNotFound, "The instance has no open lifecycle action")
		return nil, status, answer
	case 1:
		return open[0], 0, nil
	}
	status, answer := fail(http.StatusConflict, "The instance waits for several lifecycle hooks: name the hook")
	return nil, status, answer
}

func (l *action) complete(result, by string, now time.Time) {
	r := autoscaling.LifecycleActionResult(result)
	l.Result, l.CompletedBy, l.CompletedAt = &r, &by, &now
}

func (a *Autoscaling) heartbeat(r *request) (int, any) {
	action, status, answer := a.open(r, decode[autoscaling.InstanceLifecycleActionHeartbeat](r).LifecycleHookName)
	if action == nil {
		return status, answer
	}
	action.ExpiresAt = a.now().Add(action.timeout)
	if action.ExpiresAt.After(action.GlobalTimeoutAt) {
		action.ExpiresAt = action.GlobalTimeoutAt
	}
	return http.StatusOK, action.LifecycleAction
}

// ---- The controller

// Pass is one round of the controller: every instance takes one step at most, the groups get
// their size, and the messages are sent.
func (a *Autoscaling) Pass() {
	a.mu.Lock()
	for _, g := range slices.Clone(a.groups) {
		a.pass(g)
	}
	a.mu.Unlock()
	a.deliver()
}

func (a *Autoscaling) pass(g *autoscaling.Group) {
	if deref(g.MarkedForDeletion) {
		a.dissolve(g)
		return
	}
	for _, i := range a.of(g) {
		a.step(g, i)
	}
	a.refresh(g)
	a.clamp(g)
	want := g.DesiredCapacity
	var staying []*instance
	for _, i := range a.of(g) {
		if !strings.HasPrefix(i.state(), "Terminating") && i.TerminationRequested == nil {
			staying = append(staying, i)
		}
	}
	for n := len(staying); n < want; n++ {
		a.launch(g)
	}
	for n := len(staying); n > want; n-- {
		a.terminate(g, staying[len(staying)-n])
	}
}

// dissolve takes a group a step closer to its end. The machines go without the hooks.
func (a *Autoscaling) dissolve(g *autoscaling.Group) {
	for _, i := range a.of(g) {
		if i.state() == "Terminating" {
			a.remove(i)
			continue
		}
		i.actions = nil
		i.enter("Terminating", "terminating", a.now())
	}
	if len(a.of(g)) == 0 {
		a.groups = slices.DeleteFunc(a.groups, func(x *autoscaling.Group) bool { return x == g })
		a.hooks = slices.DeleteFunc(a.hooks, func(h *autoscaling.LifecycleHook) bool { return h.AutoscalingGroupID == g.ID })
		a.attachments = slices.DeleteFunc(a.attachments, func(l *autoscaling.LoadBalancerAttachment) bool {
			return l.AutoscalingGroupID == g.ID
		})
	}
}

func (a *Autoscaling) launch(g *autoscaling.Group) {
	if t := a.template(g.LaunchTemplateID); t != nil && !a.engine.hasTemplate(t.versions[len(t.versions)-1].TemplateID.String()) {
		a.started(g, "Entity not found: GetVmTemplate")
		return
	}
	a.started(g, a.fault)
	if a.fault != "" {
		return
	}
	a.launched++
	id, now, template := uuid.New(), a.now(), g.LaunchTemplateID
	healthy := autoscaling.InstanceHealthStatus("Healthy")
	i := &instance{
		Instance: autoscaling.Instance{
			ID: uuid.New(), InstanceID: id, AutoscalingGroupID: &g.ID, LaunchTemplateID: &template,
			HealthStatus: &healthy, CreatedAt: databaseTime(now),
		},
		name: fmt.Sprintf("%s-%s", g.NamingTemplate, id.String()[:8]), token: uuid.NewString(),
		address: fmt.Sprintf("10.128.%d.%d", a.launched/250, a.launched%250+1),
	}
	if t := a.template(template); t != nil {
		version := t.LatestVersion
		i.LaunchTemplateVersion = &version
	}
	i.enter("Pending", "launching", now)
	a.instances = append(a.instances, i)
	a.engine.Launch(id.String(), i.name)
	for _, nic := range deref(g.NetworkInterfaces) {
		a.ovn.plug(id.String(), a.engine.networkName(nic.NetworkID.String()), deref(nic.SecurityGroupIds))
	}
}

func (a *Autoscaling) terminate(g *autoscaling.Group, i *instance) {
	i.enter("Terminating", "terminating", a.now())
	i.actions = nil
	if i.force {
		a.remove(i)
	} else if a.wait(g, i, terminating) {
		i.enter("Terminating:Wait", "terminating", a.now())
	}
}

func (a *Autoscaling) remove(i *instance) {
	a.engine.mu.Lock()
	held := a.engine.held(i.InstanceID.String())
	a.engine.mu.Unlock()
	if held {
		return // it cannot detach the disk, and tries again
	}
	a.instances = slices.DeleteFunc(a.instances, func(x *instance) bool { return x == i })
	a.ovn.unplug(i.InstanceID.String())
	a.engine.Remove(i.InstanceID.String())
}

// step takes an instance to its next state.
func (a *Autoscaling) step(g *autoscaling.Group, i *instance) {
	if i.TerminationRequested != nil && !strings.HasPrefix(i.state(), "Terminating") {
		a.terminate(g, i)
		return
	}
	done, abandoned := i.results(a.now())
	switch i.state() {
	case "Pending":
		if !a.engine.runs(i.InstanceID.String()) {
			return
		}
		if a.wait(g, i, launching) {
			i.enter("Pending:Wait", "launching", a.now())
			return
		}
		a.serve(i)
	case "Pending:Wait":
		switch {
		case abandoned:
			// deleted without the terminating hooks; the group launches another one
			a.remove(i)
		case done:
			a.serve(i)
		}
	case "Terminating":
		a.remove(i)
	case "Terminating:Wait":
		if done || abandoned || i.force {
			i.enter("Terminating:Proceed", "terminating", a.now())
		}
	case "Terminating:Proceed":
		a.remove(i)
	}
}

func (a *Autoscaling) serve(i *instance) {
	now, provisioned := a.now(), true
	i.Provisioned, i.ProvisionedAt = &provisioned, &now
	i.enter("InService", "up", now)
}

// results tells whether all actions are completed, and whether one was abandoned.
func (i *instance) results(now time.Time) (done, abandoned bool) {
	done = true
	for _, action := range i.actions {
		if action.Result == nil && !now.Before(action.ExpiresAt) {
			action.complete(action.byDefault, "timeout", now)
		}
		done = done && action.Result != nil
		abandoned = abandoned || string(deref(action.Result)) == resultAbandon
	}
	return done, abandoned
}

// wait starts the actions of the hooks the group has at this moment.
func (a *Autoscaling) wait(g *autoscaling.Group, i *instance, transition string) bool {
	i.actions = nil
	for _, h := range a.hooksOf(g.ID) {
		if string(h.Transition) != transition {
			continue
		}
		now, timeout := a.now(), time.Duration(deref(h.HeartbeatTimeout))*time.Second
		l := &action{
			LifecycleAction: autoscaling.LifecycleAction{
				AutoscalingGroupID: g.ID, InstanceID: i.InstanceID, LifecycleHookID: &h.ID, LifecycleHookName: h.Name,
				Transition: autoscaling.LifecycleActionTransition(transition), StartedAt: now,
				ExpiresAt: now.Add(timeout), GlobalTimeoutAt: now.Add(min(globalTimeout, 100*timeout)),
			},
			token: uuid.NewString(), timeout: timeout, byDefault: string(deref(h.DefaultResult)),
			own: h.NotificationTargetID == nil,
		}
		i.actions = append(i.actions, l)
		if h.NotificationTargetID != nil {
			a.messages = append(a.messages, message{*h.NotificationTargetID, transition, a.actionMessage(g, i, h, l)})
		}
	}
	return len(i.actions) > 0
}

// ---- Messages

func (a *Autoscaling) stamp(body object) object {
	body["Service"], body["RequestId"] = "oVirt Autoscaling", uuid.NewString()
	body["Time"] = a.now().Format("2006-01-02T15:04:05.000Z")
	return body
}

func (a *Autoscaling) test(target uuid.UUID, about object) {
	about["Event"] = "autoscaling:TEST_NOTIFICATION"
	a.messages = append(a.messages, message{target, "autoscaling:TEST_NOTIFICATION", a.stamp(about)})
}

func (a *Autoscaling) actionMessage(g *autoscaling.Group, i *instance, h *autoscaling.LifecycleHook, l *action) object {
	body := a.stamp(object{
		"Origin": "AutoScalingGroup", "Destination": "EC2", "LifecycleActionToken": l.token,
		"AutoScalingGroupName": g.Name, "AutoScalingGroupId": g.ID, "LifecycleHookName": h.Name,
		"EC2InstanceId": i.InstanceID, "LifecycleTransition": l.Transition, "VmName": i.name,
		"IpAddresses": []string{i.address}, "Tags": a.tags(g), "HeartbeatTimeout": int(l.timeout.Seconds()),
		"HeartbeatDeadline": l.ExpiresAt.Format("2006-01-02T15:04:05.000Z"),
		"CompleteUrl":       a.URL + "/v2/lifecycle-actions/" + l.token + "/complete",
		"HeartbeatUrl":      a.URL + "/v2/lifecycle-actions/" + l.token + "/heartbeat",
	})
	if h.NotificationMetadata != nil {
		body["NotificationMetadata"] = *h.NotificationMetadata
	}
	if string(l.Transition) == launching {
		body["Origin"], body["Destination"], body["InstanceToken"] = "EC2", "AutoScalingGroup", i.token
	}
	return body
}

// deliver sends the messages. What a target does not take is sent again after the next pass.
func (a *Autoscaling) deliver() {
	a.mu.Lock()
	messages := a.messages
	a.messages = nil
	a.mu.Unlock()
	for _, m := range messages {
		a.mu.Lock()
		to := find(a.targets, func(t *target) bool { return t.ID == m.target })
		var address, key string
		if to != nil {
			address, key = deref(to.URL), to.secret
		}
		now := a.now()
		a.mu.Unlock()
		if address != "" && !post(address, key, m, now) {
			a.mu.Lock()
			a.messages = append(a.messages, m)
			a.mu.Unlock()
		}
	}
}

func post(address, key string, m message, now time.Time) bool {
	body, err := json.Marshal(m.body)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return false
	}
	timestamp := strconv.FormatInt(now.Unix(), 10)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Autoscaling-Event", m.event)
	r.Header.Set("X-Autoscaling-Timestamp", timestamp)
	if key != "" {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(timestamp + "." + string(body)))
		r.Header.Set("X-Autoscaling-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode < 300
}

// Objects names what clients have created and not deleted. The notification targets are not in
// it: they are for the whole service.
func (a *Autoscaling) Objects() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var names []string
	for _, t := range a.templates {
		names = append(names, "launch template "+t.Name)
	}
	for _, g := range a.groups {
		names = append(names, "group "+g.Name)
	}
	for _, i := range a.instances {
		names = append(names, "instance "+i.name)
	}
	slices.Sort(names)
	return names
}

// SetUnhealthy makes the group replace an instance, as after its virtual machine went down.
func (a *Autoscaling) SetUnhealthy(vm uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := find(a.instances, func(i *instance) bool { return i.InstanceID == vm }); i != nil {
		how := autoscaling.InstanceTerminationRequested("drain")
		i.TerminationRequested = &how
	}
}

// SetHealth is what the health check says about an instance. Nothing is done about it.
func (a *Autoscaling) SetHealth(vm uuid.UUID, status autoscaling.InstanceHealthStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := find(a.instances, func(i *instance) bool { return i.InstanceID == vm }); i != nil {
		i.HealthStatus = &status
	}
}

// Detach makes a VM no instance any more: it runs on.
func (a *Autoscaling) Detach(vm uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.instances = slices.DeleteFunc(a.instances, func(i *instance) bool { return i.InstanceID == vm })
}

// Lose forgets an instance and its virtual machine without any hook.
func (a *Autoscaling) Lose(vm uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := find(a.instances, func(i *instance) bool { return i.InstanceID == vm }); i != nil {
		a.remove(i)
	}
}

// Action returns the open lifecycle action of an instance, or nil.
func (a *Autoscaling) Action(vm uuid.UUID) *autoscaling.LifecycleAction {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := find(a.instances, func(i *instance) bool { return i.InstanceID == vm }); i != nil {
		for _, l := range i.actions {
			if l.Result == nil {
				copied := l.LifecycleAction
				return &copied
			}
		}
	}
	return nil
}

// Exists tells whether an instance is there.
func (a *Autoscaling) Exists(vm uuid.UUID) bool { return a.stateOf(vm) != "" }

// InService tells whether the load balancers have an instance.
func (a *Autoscaling) InService(vm uuid.UUID) bool { return a.stateOf(vm) == "InService" }

func (a *Autoscaling) stateOf(vm uuid.UUID) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := find(a.instances, func(i *instance) bool { return i.InstanceID == vm }); i != nil {
		return i.state()
	}
	return ""
}

// Waiting returns the instances of a group in Pending:Wait with their names: those a test has to
// play.
func (a *Autoscaling) Waiting(group string) map[uuid.UUID]string {
	return a.In(group, "Pending:Wait")
}

// In returns the instances of a group in a state with their names.
func (a *Autoscaling) In(group, state string) map[uuid.UUID]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	waiting := map[uuid.UUID]string{}
	for _, g := range a.groups {
		for _, i := range a.of(g) {
			if g.Name == group && i.state() == state {
				waiting[i.InstanceID] = i.name
			}
		}
	}
	return waiting
}
