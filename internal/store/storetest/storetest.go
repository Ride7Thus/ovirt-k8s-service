// Package storetest gives the tests of other packages a database of their own.
package storetest

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// databaseEnv is the URL of an empty PostgreSQL; `make test-db` sets it.
const databaseEnv = "OVKS_TEST_DATABASE_URL"

// DB is a store with its tables, and the tables themselves.
type DB struct {
	*store.Store
	Rows *gorm.DB
}

// New makes a store in a schema of its own. The test is skipped without a database.
func New(t *testing.T) *DB {
	t.Helper()
	url := os.Getenv(databaseEnv)
	if url == "" {
		t.Skip(databaseEnv + " is not set: run make test-db")
	}
	path := filepath.Join(t.TempDir(), "secret.key")
	if err := os.WriteFile(path, []byte("1 "+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := seal.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	name := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s, err := store.Open(t.Context(), secret.New(url), name, keys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	rows, err := gorm.Open(postgres.Open(url+separator+"search_path="+name), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{SingularTable: true}, Logger: logger.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := rows.DB(); err == nil {
			_ = pool.Close()
		}
	})
	return &DB{Store: s, Rows: rows}
}

// Insert adds rows.
func (d *DB) Insert(t *testing.T, rows ...any) {
	t.Helper()
	for _, row := range rows {
		if err := d.Rows.WithContext(t.Context()).Create(row).Error; err != nil {
			t.Fatalf("%T: %v", row, err)
		}
	}
}

// Save writes all columns of a row that is there.
func (d *DB) Save(t *testing.T, row any) {
	t.Helper()
	if err := d.Rows.WithContext(t.Context()).Select("*").Updates(row).Error; err != nil {
		t.Fatal(err)
	}
}

// AddCluster adds a cluster that is being created, with its addresses.
func (d *DB) AddCluster(t *testing.T, name string) *store.Cluster {
	t.Helper()
	if err := d.Rows.WithContext(t.Context()).Where("version = ?", "1.37").FirstOrCreate(&store.KubernetesVersion{
		Version: "1.37", Status: openapi.KubernetesVersionStatusAvailable, DefaultOS: "rocky-9",
		Images: []store.KubernetesVersionImage{{OS: "rocky-9", Patch: "1.37.4", TemplateID: uuid.New()}},
	}).Error; err != nil {
		t.Fatal(err)
	}
	endpoint, vip, version := "https://203.0.113.10:6443", "10.0.0.2", "1.37.4"
	id := uuid.New()
	cluster := &store.Cluster{
		ID: id, ShortID: id.String()[:8], Name: name, KubernetesVersion: "1.37", OS: "rocky-9", ControlPlaneReplicas: 1, ControlPlaneCPU: 2,
		ControlPlaneMemoryGB: 4, ControlPlaneDiskSizeGB: 40, VnicProfileID: uuid.New(), SubnetID: uuid.New(),
		ExternalNetworkID: uuid.New(), PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12",
		Status: openapi.ClusterStatusCREATING, Endpoint: &endpoint, VIPAddress: &vip, PlatformVersion: &version,
	}
	d.Insert(t, cluster)
	return cluster
}

// Events returns the reasons of the events of a cluster.
func (d *DB) Events(t *testing.T, cluster uuid.UUID) []string {
	t.Helper()
	reasons := []string{}
	if err := d.Rows.WithContext(t.Context()).Model(&store.Event{}).Where("cluster_id = ?", cluster).Order("id").
		Pluck("reason", &reasons).Error; err != nil {
		t.Fatal(err)
	}
	return reasons
}
