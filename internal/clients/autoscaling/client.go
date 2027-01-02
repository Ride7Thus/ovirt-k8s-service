// Package autoscaling is the client of ovirt-autoscaling: the groups of virtual machines of a
// cluster. The types and the requests in autoscaling.gen.go come from its contract, see
// `make generate`.
package autoscaling

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Name of the service.
	Name = "autoscaling"
	// MinVersion is the first one that keeps others from changing the groups of a service. One before
	// 2.3.0 drains nodes itself, in the one Kubernetes cluster it knows. 2.1.0 deletes the persistent
	// volumes attached to a VM together with it.
	MinVersion = "2.4.0"
)

// Client calls ovirt-autoscaling with the account of the engine client.
type Client struct {
	transport *clients.Transport
	api       *rawClient
	// instance sends requests with the token of an instance
	instance *rawClient
}

// New makes the client. address is what comes before /v2. The service accepts the tokens of the
// engine.
func New(address string, token *clients.Token, web *http.Client) (*Client, error) {
	c := &Client{transport: &clients.Transport{
		Service: Name, HTTP: web, Message: message,
		Token: token, Refused: []int{http.StatusUnauthorized}, Authorize: engine.Authorize,
	}}
	var err error
	if c.api, err = NewClient(address, WithHTTPClient(c.transport), WithRequestEditorFn(acceptJSON)); err != nil {
		return nil, err
	}
	bare := &clients.Transport{Service: Name, HTTP: web, Message: message}
	c.instance, err = NewClient(address, WithHTTPClient(bare), WithRequestEditorFn(acceptJSON))
	return c, err
}

func acceptJSON(_ context.Context, r *http.Request) error {
	r.Header.Set("Accept", "application/json")
	return nil
}

// VersionError tells that the service is too old to work with.
type VersionError struct{ Found string }

func (e *VersionError) Error() string {
	return fmt.Sprintf("ovirt-autoscaling %s is too old: %s or later is needed", e.Found, MinVersion)
}

// CheckVersion returns the version of the service, with a *VersionError when it is too old. No
// cluster may be created then.
func (c *Client) CheckVersion(ctx context.Context) (string, error) {
	info, err := read[Info](c, one(c.api.GetInfo(ctx)))
	if err != nil {
		return "", err
	}
	found, ok := numbers(info.Version)
	needed, _ := numbers(MinVersion)
	if !ok || less(found, needed) {
		return info.Version, &VersionError{Found: info.Version}
	}
	return info.Version, nil
}

// numbers reads "2.1.0", also at the start of "2.1.0.dev3".
func numbers(version string) (n [3]int, ok bool) {
	parts := strings.SplitN(version, ".", 4)
	if len(parts) < 3 {
		return n, false
	}
	for i := range n {
		digits := parts[i]
		if end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); end >= 0 && i == 2 {
			digits = digits[:end]
		}
		number, err := strconv.Atoi(digits)
		if err != nil {
			return n, false
		}
		n[i] = number
	}
	return n, true
}

func less(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// ClusterProfile reads a cluster configuration profile.
func (c *Client) ClusterProfile(ctx context.Context, id uuid.UUID) (ClusterProfile, error) {
	return read[ClusterProfile](c, one(c.api.GetClusterProfile(ctx, id)))
}

// Room is how many VMs of a size one group with this profile can have. The service lowers the desired
// capacity of a group to that, without an error.
func (p ClusterProfile) Room(cpu, gigabytes int32) int32 {
	return int32(min(p.CPUMax/int(cpu), p.RAMMax/int(gigabytes), math.MaxInt32)) // #nosec G115 -- cut off
}

// LaunchTemplates lists the launch templates. Their names are unique.
func (c *Client) LaunchTemplates(ctx context.Context) ([]LaunchTemplate, error) {
	return read[[]LaunchTemplate](c, one(c.api.ListLaunchTemplates(ctx, nil)))
}

// CreateLaunchTemplate creates a launch template with its version 1.
func (c *Client) CreateLaunchTemplate(ctx context.Context, body LaunchTemplateCreate) (LaunchTemplate, error) {
	return read[LaunchTemplate](c, one(c.api.CreateLaunchTemplate(ctx, body)))
}

// UpdateLaunchTemplate changes the fields that are not nil.
func (c *Client) UpdateLaunchTemplate(ctx context.Context, id uuid.UUID, body LaunchTemplateUpdate) (LaunchTemplate, error) {
	return read[LaunchTemplate](c, one(c.api.UpdateLaunchTemplate(ctx, id, body)))
}

// DeleteLaunchTemplate is a conflict while a group uses it.
func (c *Client) DeleteLaunchTemplate(ctx context.Context, id uuid.UUID) error {
	return done(one(c.api.DeleteLaunchTemplate(ctx, id)))
}

// LaunchTemplateVersions lists the versions of a launch template.
func (c *Client) LaunchTemplateVersions(ctx context.Context, id uuid.UUID) ([]LaunchTemplateVersion, error) {
	return read[[]LaunchTemplateVersion](c, one(c.api.ListLaunchTemplateVersions(ctx, id)))
}

// CreateLaunchTemplateVersion adds a version to a launch template.
func (c *Client) CreateLaunchTemplateVersion(ctx context.Context, id uuid.UUID, body LaunchTemplateVersionCreate) (LaunchTemplateVersion, error) {
	return read[LaunchTemplateVersion](c, one(c.api.CreateLaunchTemplateVersion(ctx, id, body)))
}

// NotificationTargets lists the notification targets. Their names are unique.
func (c *Client) NotificationTargets(ctx context.Context) ([]NotificationTarget, error) {
	return read[[]NotificationTarget](c, one(c.api.ListNotificationTargets(ctx, nil)))
}

// CreateNotificationTarget creates a target; it gets a test notification.
func (c *Client) CreateNotificationTarget(ctx context.Context, body NotificationTargetCreate) (NotificationTarget, error) {
	return read[NotificationTarget](c, one(c.api.CreateNotificationTarget(ctx, body)))
}

// UpdateNotificationTarget changes the fields that are not nil.
func (c *Client) UpdateNotificationTarget(ctx context.Context, id uuid.UUID, body NotificationTargetUpdate) (NotificationTarget, error) {
	return read[NotificationTarget](c, one(c.api.UpdateNotificationTarget(ctx, id, body)))
}

// Groups lists all groups. Their names are unique.
func (c *Client) Groups(ctx context.Context) ([]Group, error) {
	return read[[]Group](c, one(c.api.ListGroups(ctx, nil)))
}

// CreateGroup creates a group. Create it empty: the lifecycle hooks do not apply to the machines
// that are on their way already. The service accepts security groups only on a network of
// ovirt-provider-ovn with port security.
func (c *Client) CreateGroup(ctx context.Context, body GroupCreate) (Group, error) {
	return read[Group](c, one(c.api.CreateGroup(ctx, body)))
}

// Group reads a group.
func (c *Client) Group(ctx context.Context, id uuid.UUID) (Group, error) {
	return read[Group](c, one(c.api.GetGroup(ctx, id)))
}

// UpdateGroup changes the fields that are not nil.
func (c *Client) UpdateGroup(ctx context.Context, id uuid.UUID, body GroupUpdate) (Group, error) {
	return read[Group](c, one(c.api.UpdateGroup(ctx, id, body)))
}

// DeleteGroup marks a group for deletion: it is gone, "not found", when its machines are. They
// are deleted without the terminating hooks.
func (c *Client) DeleteGroup(ctx context.Context, id uuid.UUID) error {
	return done(one(c.api.DeleteGroup(ctx, id)))
}

// SetDesiredCapacity sets the size of a group, within its limits.
func (c *Client) SetDesiredCapacity(ctx context.Context, id uuid.UUID, size int) (Group, error) {
	return read[Group](c, one(c.api.SetDesiredCapacity(ctx, id, DesiredCapacity{DesiredCapacity: size})))
}

// SuspendReplacement keeps a group from replacing unhealthy instances by itself. It may be asked for
// again.
func (c *Client) SuspendReplacement(ctx context.Context, id uuid.UUID, reason string) error {
	return done(one(c.api.SuspendProcesses(ctx, id, SuspendProcesses{
		Processes: &[]SuspendProcessesProcesses{SuspendProcessesProcessesReplaceUnhealthy}, Reason: &reason,
	})))
}

// GroupInstances lists the instances of a group.
func (c *Client) GroupInstances(ctx context.Context, id uuid.UUID) ([]Instance, error) {
	return read[[]Instance](c, one(c.api.ListGroupInstances(ctx, id)))
}

// Activities lists the last changes of a group, the newest first.
func (c *Client) Activities(ctx context.Context, id uuid.UUID, limit int) ([]Activity, error) {
	return read[[]Activity](c, one(c.api.ListActivities(ctx, id, &ListActivitiesParams{Limit: &limit})))
}

// StartInstanceRefresh replaces the instances that are not of the launch template version the group
// launches. A new one is good as soon as it is in service: its launching hook waits for the node. "Conflict":
// there is an active refresh.
func (c *Client) StartInstanceRefresh(ctx context.Context, group uuid.UUID) (InstanceRefresh, error) {
	return read[InstanceRefresh](c, one(c.api.StartInstanceRefresh(ctx, group,
		InstanceRefreshCreate{Preferences: &RefreshPreferences{SkipMatching: new(true), InstanceWarmup: new(0)}})))
}

// InstanceRefreshes lists the last refreshes of a group, the newest first.
func (c *Client) InstanceRefreshes(ctx context.Context, group uuid.UUID) ([]InstanceRefresh, error) {
	return read[[]InstanceRefresh](c, one(c.api.ListInstanceRefreshes(ctx, group)))
}

// LifecycleHooks lists the hooks of a group. Their names are unique in it.
func (c *Client) LifecycleHooks(ctx context.Context, group uuid.UUID) ([]LifecycleHook, error) {
	return read[[]LifecycleHook](c, one(c.api.ListLifecycleHooks(ctx, group)))
}

// CreateLifecycleHook adds a hook to a group. It applies to the transitions that start later.
func (c *Client) CreateLifecycleHook(ctx context.Context, group uuid.UUID, body LifecycleHookCreate) (LifecycleHook, error) {
	return read[LifecycleHook](c, one(c.api.CreateLifecycleHook(ctx, group, body)))
}

// LoadBalancers lists the pools a group is attached to.
func (c *Client) LoadBalancers(ctx context.Context, group uuid.UUID) ([]LoadBalancerAttachment, error) {
	return read[[]LoadBalancerAttachment](c, one(c.api.ListLoadBalancers(ctx, group)))
}

// AttachLoadBalancer makes the instances of a group members of a pool.
func (c *Client) AttachLoadBalancer(ctx context.Context, group uuid.UUID, body LoadBalancerAttachmentCreate) (LoadBalancerAttachment, error) {
	return read[LoadBalancerAttachment](c, one(c.api.AttachLoadBalancer(ctx, group, body)))
}

// Instance reads an instance by the id of its virtual machine.
func (c *Client) Instance(ctx context.Context, vm uuid.UUID) (Instance, error) {
	return read[Instance](c, one(c.api.GetInstance(ctx, vm)))
}

// DeleteInstance removes an instance: with the termination notice and the hooks, or at once with
// Force.
func (c *Client) DeleteInstance(ctx context.Context, vm uuid.UUID, params DeleteInstanceParams) error {
	return done(one(c.api.DeleteInstance(ctx, vm, &params)))
}

// InstanceMetadata reads the metadata of an instance with the token of the caller instead of the
// account of the service. An answer does not prove that the caller is the instance: the token of
// an engine user is accepted too. Compare the token with Lifecycle.InstanceToken.
func (c *Client) InstanceMetadata(ctx context.Context, vm uuid.UUID, token secret.Text) (InstanceMetadata, error) {
	return read[InstanceMetadata](c, one(c.instance.GetInstanceMetadata(ctx, vm,
		func(_ context.Context, r *http.Request) error {
			r.Header.Set("X-Auth-Token", token.Reveal())
			return nil
		})))
}

// LifecycleActions lists the lifecycle actions of an instance, open and completed.
func (c *Client) LifecycleActions(ctx context.Context, vm uuid.UUID) ([]LifecycleAction, error) {
	return read[[]LifecycleAction](c, one(c.api.ListInstanceLifecycleActions(ctx, vm)))
}

// CompleteLifecycleAction ends the wait of an instance for a hook. "Not found": it does not wait.
func (c *Client) CompleteLifecycleAction(ctx context.Context, vm uuid.UUID, hook string, result InstanceLifecycleActionResultResult) (LifecycleAction, error) {
	return read[LifecycleAction](c, one(c.api.CompleteInstanceLifecycleAction(ctx, vm,
		InstanceLifecycleActionResult{LifecycleHookName: &hook, Result: result})))
}

// ExtendLifecycleAction gives an instance that waits for a hook the heartbeat timeout once more,
// up to the global timeout of the action. "Not found": it does not wait.
func (c *Client) ExtendLifecycleAction(ctx context.Context, vm uuid.UUID, hook string) (LifecycleAction, error) {
	return read[LifecycleAction](c, one(c.api.RecordInstanceLifecycleActionHeartbeat(ctx, vm,
		InstanceLifecycleActionHeartbeat{LifecycleHookName: &hook})))
}

// answer is what a method of the generated client returns.
type answer struct {
	response *http.Response
	err      error
}

func one(response *http.Response, err error) answer { return answer{response, err} }

// read decodes the JSON of a success; the transport has turned the rest into errors.
func read[T any](c *Client, a answer) (T, error) {
	var value T
	if a.err != nil {
		return value, a.err
	}
	defer func() { _ = a.response.Body.Close() }()
	err := c.transport.Decode(a.response, &value)
	return value, err
}

// done is for answers nobody needs.
func done(a answer) error {
	if a.err == nil {
		_ = a.response.Body.Close()
	}
	return a.err
}

// released tells what helps when the account of this service was deleted and added again: it is another user then.
const released = ". If that is the account of this service, and was made anew: release what it manages with " +
	"ovirt-autoscaling-setup managed release on the host of ovirt-autoscaling, then restart ovirt-k8s-service"

// message reads the errors of FastAPI: {"detail": <text>} or a list of the invalid fields.
func message(body []byte) string {
	var fault struct {
		Detail json.RawMessage `json:"detail"`
		Code   string          `json:"code"`
	}
	if json.Unmarshal(body, &fault) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(fault.Detail, &text) == nil {
		if fault.Code == string(ErrorCodeManaged) {
			text += released
		}
		return text
	}
	var fields []struct {
		Loc []any  `json:"loc"`
		Msg string `json:"msg"`
	}
	if json.Unmarshal(fault.Detail, &fields) != nil {
		return ""
	}
	texts := make([]string, len(fields))
	for i, field := range fields {
		var path []string
		for _, step := range field.Loc {
			path = append(path, fmt.Sprint(step))
		}
		texts[i] = strings.Join(path, ".") + ": " + field.Msg
	}
	return strings.Join(texts, "; ")
}
