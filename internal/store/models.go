package store

import (
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// The rows of the tables. The migrations define the tables, not these models (no AutoMigrate): a
// change needs both, and a test compares them.
//
// A field with a default takes it when it is zero at an insert. An update by a struct leaves out
// its zero fields: name the columns, Select("status", "status_reason").Updates(&row).

// KubernetesVersion is a version of the catalog.
type KubernetesVersion struct {
	Version string `gorm:"primaryKey"`
	Status  openapi.KubernetesVersionStatus
	// DefaultOS is one of Images
	DefaultOS string
	Images    []KubernetesVersionImage `gorm:"foreignKey:Version"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// KubernetesVersionImage is the image of the nodes with an operating system.
type KubernetesVersionImage struct {
	Version    string `gorm:"primaryKey"`
	OS         string `gorm:"primaryKey"`
	Patch      string
	TemplateID uuid.UUID
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Image returns the image with an operating system, or nil.
func (v *KubernetesVersion) Image(os string) *KubernetesVersionImage {
	for i := range v.Images {
		if v.Images[i].OS == os {
			return &v.Images[i]
		}
	}
	return nil
}

// Cluster is a cluster: what the user wants and what there is.
type Cluster struct {
	ID uuid.UUID `gorm:"primaryKey"`
	// ShortID names the objects in the other services: ovks-<ShortID>-...
	ShortID string
	Name    string

	KubernetesVersion string
	// OS is the one of the control plane; it never changes
	OS                     string
	ControlPlaneReplicas   int32
	ControlPlaneCPU        int32
	ControlPlaneMemoryGB   int32 `gorm:"column:control_plane_memory_gb"`
	ControlPlaneDiskSizeGB int32 `gorm:"column:control_plane_disk_size_gb"`
	VnicProfileID          uuid.UUID
	SubnetID               uuid.UUID
	VipSubnetID            *uuid.UUID
	ExternalNetworkID      uuid.UUID
	PodCIDR                string `gorm:"column:pod_cidr"`
	ServiceCIDR            string `gorm:"column:service_cidr"`
	OvirtClusterID         *uuid.UUID
	SSHAuthorizedKeys      []string `gorm:"column:ssh_authorized_keys;serializer:json;default:'[]'"`
	DeletionProtection     bool
	Tags                   map[string]string `gorm:"serializer:json;default:'{}'"`

	Status       openapi.ClusterStatus
	StatusReason *string
	// Endpoint is the address of the API for users and for this service, https://<floating IP>:6443
	Endpoint *string
	// InternalEndpoint is the address of the API by name for the VMs in its network; nil: there is no DNS
	InternalEndpoint *string
	// VIPAddress is the address of the API for the nodes
	VIPAddress      *string `gorm:"column:vip_address"`
	CACertificate   *string `gorm:"column:ca_certificate"`
	PlatformVersion *string
	// TemplateID is the image of the control plane; the catalog may have a newer one
	TemplateID *uuid.UUID
	// UpdatingSince is when the last upgrade was asked for
	UpdatingSince *time.Time
	// RestoreID is the backup the control plane is to start from, until it has
	RestoreID *uuid.UUID
	// DataGeneration counts the restores: each has a data disk of its own
	DataGeneration int32
	// DataOldest is the first generation whose disk may be there
	DataOldest int32
	Issues     []openapi.HealthIssue `gorm:"serializer:json;default:'[]'"`
	// APISeenAt is the first answer of the Kubernetes API; from then on the init role moves only with the
	// data disk. The restore of several control plane nodes begins without it, as a new cluster does
	APISeenAt *time.Time `gorm:"column:api_seen_at"`
	// TouchedAt is when something happened that the controller should look at now
	TouchedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ClusterLoadBalancers are the application load balancers of a cluster as they were seen last, for the users: nothing
// is decided by them.
type ClusterLoadBalancers struct {
	ClusterID uuid.UUID              `gorm:"primaryKey"`
	Items     []openapi.LoadBalancer `gorm:"serializer:json;default:'[]'"`
	UpdatedAt time.Time
}

// ClusterStep is a step of the creation of a cluster.
type ClusterStep struct {
	ClusterID  uuid.UUID               `gorm:"primaryKey"`
	Step       openapi.ClusterStepName `gorm:"primaryKey"`
	State      openapi.ClusterStepState
	StartedAt  *time.Time
	FinishedAt *time.Time
	Message    *string
}

// clusterSecret is a private key or a token of a cluster. Only this package sees the row: use
// SetClusterSecret and ClusterSecret.
type clusterSecret struct {
	ClusterID uuid.UUID `gorm:"primaryKey"`
	Name      string    `gorm:"primaryKey"`
	// Value is encrypted (internal/seal)
	Value     []byte
	UpdatedAt time.Time
}

// NodeGroup is a group of workers.
type NodeGroup struct {
	ID        uuid.UUID `gorm:"primaryKey"`
	ClusterID uuid.UUID
	Name      string
	// KubernetesVersion, OS, Patch and TemplateID are the image of its nodes; the catalog may have a
	// newer one
	KubernetesVersion string
	OS                string
	Patch             string
	TemplateID        uuid.UUID
	MinSize           int32
	DesiredSize       int32
	MaxSize           int32
	// Autoscaling: a cluster-autoscaler sets DesiredSize
	Autoscaling bool
	// Leaving are the VMs it has chosen to go, until they are gone; DesiredSize is without them
	Leaving        []uuid.UUID `gorm:"serializer:json;default:'[]'"`
	CPU            int32
	MemoryGB       int32             `gorm:"column:memory_gb"`
	DiskSizeGB     int32             `gorm:"column:disk_size_gb"`
	Labels         map[string]string `gorm:"serializer:json;default:'{}'"`
	Taints         []openapi.Taint   `gorm:"serializer:json;default:'[]'"`
	OvirtClusterID *uuid.UUID
	VnicProfileID  *uuid.UUID
	// RetiredLabels and RetiredTaints are what it once had and has no more
	RetiredLabels []string        `gorm:"serializer:json;default:'[]'"`
	RetiredTaints []openapi.Taint `gorm:"serializer:json;default:'[]'"`
	Status        openapi.NodeGroupStatus
	StatusReason  *string
	// ShortSince is since when it has fewer nodes than desired
	ShortSince *time.Time
	// DeleteNow: without draining the nodes
	DeleteNow bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Node is a VM of a cluster.
type Node struct {
	VMID      uuid.UUID `gorm:"column:vm_id;primaryKey"`
	ClusterID uuid.UUID
	// NodeGroupID is nil for the control plane
	NodeGroupID *uuid.UUID
	Name        string
	Role        openapi.NodeRole
	// IsInit marks the control plane node that runs `kubeadm init`; the database allows one
	IsInit           bool
	BootstrapState   openapi.NodeBootstrapState
	BootstrapMessage *string
	// BootstrapKeyHash is the SHA-256 of the bootstrap key
	BootstrapKeyHash []byte
	// BootstrappedAt is when kubeadm was done on it; the node may not be ready yet
	BootstrappedAt *time.Time
	LifecycleState *string
	// Superseded: a control plane VM with the data of before a restore. It never has the init role when
	// there are several
	Superseded      bool
	KubernetesReady bool
	KubeletVersion  *string
	InternalIP      *string `gorm:"column:internal_ip"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Resource is an object in another service. It is stored before the object is created, without
// ExternalID.
type Resource struct {
	ID        int64 `gorm:"primaryKey"`
	ClusterID uuid.UUID
	// NodeGroupID is nil for an object of the cluster itself
	NodeGroupID *uuid.UUID
	Kind        string
	Name        string
	ExternalID  *string
	// TriedAt is when the object was last asked for. It is nil when that was refused, or when
	// ExternalID tells what came of it: otherwise the object may still appear.
	TriedAt   *time.Time
	Step      string
	CreatedAt time.Time
}

// Volume is a persistent volume of a cluster, on the disk of the engine with the same id.
type Volume struct {
	ID        uuid.UUID `gorm:"primaryKey"`
	ClusterID uuid.UUID
	Name      string
	// SizeBytes is the size asked for; the engine has the real one
	SizeBytes       int64
	StorageDomainID uuid.UUID
	DiskProfileID   *uuid.UUID
	// Format and Sparse are the ones of the disk
	Format string
	Sparse bool
	// State is VolumeCreating, VolumeReady or VolumeDeleting
	State string
	// TriedAt is when the disk was last asked for: without Made it may still appear
	TriedAt *time.Time
	// Made: the engine has had the disk
	Made bool
	// Problem is why it could not be detached the last time
	Problem   *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Backup is a copy of the data of a cluster, in a file of the service.
type Backup struct {
	ID        uuid.UUID `gorm:"primaryKey"`
	ClusterID uuid.UUID
	// Status: a row is there before its file. A cluster has one CREATING
	Status openapi.BackupStatus
	// StatusReason is why it could not be made the last time
	StatusReason *string
	Reason       openapi.BackupReason
	// KubernetesVersion, Patch and TemplateID are what the control plane had
	KubernetesVersion string
	Patch             string
	TemplateID        uuid.UUID
	// DataBytes is the size of the data, SHA256 its checksum; SizeBytes is the size of the file
	DataBytes  *int64
	SHA256     []byte `gorm:"column:sha256"`
	SizeBytes  *int64
	UserName   *string
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// Event is something that happened to a cluster.
type Event struct {
	ID         int64 `gorm:"primaryKey"`
	ClusterID  uuid.UUID
	Time       time.Time `gorm:"default:now()"`
	Type       openapi.EventType
	Reason     string
	Message    string
	ResourceID *string
	UserName   *string
}

// EngineEvent is an event the engine does not have yet.
type EngineEvent struct {
	ID int64 `gorm:"primaryKey"`
	// CustomID stays when the event is sent again: the engine refuses one it has
	CustomID int32
	Time     time.Time `gorm:"default:now()"`
	// Severity is one of the engine: normal, warning, error, alert
	Severity string
	Message  string
	// VMID and OvirtClusterID are what it shows the event with
	VMID           *uuid.UUID `gorm:"column:vm_id"`
	OvirtClusterID *uuid.UUID
}

// serviceSecret is a secret of the service itself, see Store.ServiceSecret.
type serviceSecret struct {
	Name      string `gorm:"primaryKey"`
	Value     []byte
	UpdatedAt time.Time
}

// controllerLease is the one row that names the active controller, see Lease.
type controllerLease struct {
	ID        int16 `gorm:"primaryKey;autoIncrement:false"`
	Holder    string
	ExpiresAt time.Time
}
