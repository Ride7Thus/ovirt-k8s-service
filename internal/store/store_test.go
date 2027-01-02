package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// databaseEnv is the URL of an empty PostgreSQL; `make test-db` sets it.
const databaseEnv = "OVKS_TEST_DATABASE_URL"

func testKeys(t *testing.T) *seal.Keys {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret.key")
	if err := os.WriteFile(path, []byte("1 "+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32))), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := seal.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// open connects to a schema; every test has one of its own.
func open(t *testing.T, schema string) *Store {
	t.Helper()
	url := os.Getenv(databaseEnv)
	if url == "" {
		t.Skip(databaseEnv + " is not set: run make test-db")
	}
	s, err := Open(t.Context(), secret.New(url), schema, testKeys(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func newSchema() string { return "test_" + strings.ReplaceAll(uuid.NewString(), "-", "") }

func migrated(t *testing.T) *Store {
	t.Helper()
	s := open(t, newSchema())
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *Store) tables(t *testing.T) []string {
	t.Helper()
	var names []string
	if err := s.db.WithContext(t.Context()).Raw("SELECT table_name FROM information_schema.tables WHERE table_schema = ? ORDER BY 1",
		s.schema).Scan(&names).Error; err != nil {
		t.Fatal(err)
	}
	return names
}

func TestOpenErrorsHideTheURL(t *testing.T) {
	for _, c := range []struct{ url, schema, want string }{
		{"", "s", "url is not set"},
		{"postgresql://u:hunter2@h:port/db", "s", "not a PostgreSQL URL"},
		{"postgresql://u:hunter2@127.0.0.1:1/db", "s", "the database"},
		{"postgresql://u:hunter2@h/db", `s"; DROP`, "schema must be"},
	} {
		_, err := Open(t.Context(), secret.New(c.url), c.schema, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", c.want, err)
		}
	}
}

func TestMigrationsForwardAndBack(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	all := s.tables(t)
	if len(all) != 16 { // 15 and the one of goose
		t.Errorf("tables: %v", all)
	}
	if err := s.migrate(t.Context(), func(p *goose.Provider) error {
		_, err := p.DownTo(t.Context(), 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if left := s.tables(t); len(left) != 1 {
		t.Errorf("left after the way back: %v", left)
	}
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if again := s.tables(t); fmt.Sprint(again) != fmt.Sprint(all) {
		t.Errorf("tables: %v", again)
	}
}

// The catalog and the clusters of before the images of several operating systems.
func TestMigrationOfTheImages(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "old")
	to := func(version int64) {
		t.Helper()
		if err := s.migrate(t.Context(), func(p *goose.Provider) error {
			if version == 1 {
				_, err := p.DownTo(t.Context(), version)
				return err
			}
			_, err := p.UpTo(t.Context(), version)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	to(1)
	var patch string
	if err := s.db.WithContext(t.Context()).Raw("SELECT patch FROM kubernetes_version WHERE template_id = ?", id).Scan(&patch).Error; err != nil || patch != "1.37.5" {
		t.Errorf("the way back: %q, %v", patch, err)
	}
	to(2)
	version, err := s.Version(t.Context(), "1.37")
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := s.Cluster(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if image := version.Image(cluster.OS); image == nil || image.OS != version.DefaultOS || image.TemplateID != id || image.Patch != "1.37.5" {
		t.Errorf("%+v, %+v", version, cluster)
	}
}

// The node groups of before had the operating system of their cluster.
func TestMigrationOfTheNodeGroups(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "old")
	g := &NodeGroup{ClusterID: id, Name: "g", MaxSize: 1}
	if err := s.AddNodeGroup(t.Context(), g, "x"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(*goose.Provider) error{
		func(p *goose.Provider) error { _, err := p.DownTo(t.Context(), 4); return err },
		func(p *goose.Provider) error { _, err := p.UpTo(t.Context(), 5); return err },
	} {
		if err := s.migrate(t.Context(), step); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.NodeGroup(t.Context(), g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.KubernetesVersion != "1.37" || got.OS != "rocky-9" || got.Patch != "1.37.5" || got.TemplateID != id {
		t.Errorf("%+v", got)
	}
}

func TestInstancesMigrateTogether(t *testing.T) {
	t.Parallel()
	schema := newSchema()
	var wait sync.WaitGroup
	for range 4 {
		s := open(t, schema)
		wait.Go(func() {
			if err := s.Migrate(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
}

func TestNewerTablesAreRefused(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	if _, err := s.pool.ExecContext(t.Context(), "INSERT INTO goose_db_version (version_id, is_applied) VALUES (9999, true)"); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(t.Context()); err == nil || !strings.Contains(err.Error(), "newer version") {
		t.Errorf("%v", err)
	}
}

func (s *Store) insert(t *testing.T, row any) {
	t.Helper()
	if err := s.db.WithContext(t.Context()).Create(row).Error; err != nil {
		t.Fatalf("%T: %v", row, err)
	}
}

// Every table has a model with exactly its columns.
func TestModelsMatchTheTables(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	models := map[string][]string{}
	for _, model := range []any{
		&KubernetesVersion{}, &KubernetesVersionImage{}, &Cluster{}, &ClusterLoadBalancers{}, &ClusterStep{}, &clusterSecret{}, &NodeGroup{}, &Node{}, &Resource{}, &Event{}, &EngineEvent{}, &Volume{}, &Backup{},
		&serviceSecret{}, &controllerLease{},
	} {
		parsed, err := schema.Parse(model, &sync.Map{}, namingStrategy)
		if err != nil {
			t.Fatal(err)
		}
		models[parsed.Table] = slices.Sorted(slices.Values(parsed.DBNames))
	}
	for _, table := range s.tables(t) {
		if table == "goose_db_version" {
			continue
		}
		var columns []string
		if err := s.db.WithContext(t.Context()).Raw("SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ?",
			s.schema, table).Scan(&columns).Error; err != nil {
			t.Fatal(err)
		}
		slices.Sort(columns)
		if !slices.Equal(columns, models[table]) {
			t.Errorf("%s:\n columns %v\n model   %v", table, columns, models[table])
		}
	}
}

// What is written comes back, with every kind of column, and what is left out has its default.
func TestRowsComeBack(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "it's a \"name\" ? $1 \\")
	var bare Cluster
	if err := s.db.WithContext(t.Context()).Take(&bare, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	if bare.Name != "it's a \"name\" ? $1 \\" || bare.Tags == nil || bare.Issues == nil || bare.SSHAuthorizedKeys == nil ||
		bare.VipSubnetID != nil || time.Since(bare.CreatedAt).Abs() > time.Minute {
		t.Errorf("%+v", bare)
	}

	now, reason := time.Now().UTC().Truncate(time.Microsecond), "reason"
	bare.Tags = map[string]string{"team": "it's"}
	bare.SSHAuthorizedKeys = []string{`a "b", c`, "d"}
	bare.Issues = []openapi.HealthIssue{{Code: openapi.HealthIssueCodeEtcdQuorumLost, Message: "m", ResourceIds: []string{"r"}}}
	bare.VipSubnetID, bare.StatusReason, bare.APISeenAt = &id, &reason, &now
	if err := s.db.WithContext(t.Context()).Select("*").Updates(&bare).Error; err != nil {
		t.Fatal(err)
	}
	group := NodeGroup{
		ID: uuid.New(), ClusterID: id, Name: "g", KubernetesVersion: "1.37", OS: "rocky-9", DesiredSize: 1, MaxSize: 2, Labels: map[string]string{"a": ""},
		Taints: []openapi.Taint{{Key: "k", Effect: openapi.TaintEffectNoSchedule}}, Status: openapi.NodeGroupStatusACTIVE,
	}
	s.insert(t, &group)
	node := Node{
		VMID: uuid.New(), ClusterID: id, NodeGroupID: &group.ID, Name: "n", Role: openapi.NodeRoleWorker,
		BootstrapState: openapi.NodeBootstrapStateReady, BootstrapKeyHash: []byte{0, 1, 0xff, '\\', '\''},
	}
	s.insert(t, &node)
	event := Event{ClusterID: id, Type: openapi.EventTypeWarning, Reason: "r", Message: "m"}
	s.insert(t, &event)
	if event.ID == 0 {
		t.Error("the event has no id")
	}

	cluster, gotGroup, gotNode := Cluster{ID: id}, NodeGroup{ID: group.ID}, Node{VMID: node.VMID}
	for _, row := range []any{&cluster, &gotGroup, &gotNode} { // by the primary key set in them
		if err := s.db.WithContext(t.Context()).Take(row).Error; err != nil {
			t.Fatalf("%T: %v", row, err)
		}
	}
	if !reflect.DeepEqual(cluster.Tags, bare.Tags) || !reflect.DeepEqual(cluster.Issues, bare.Issues) ||
		!slices.Equal(cluster.SSHAuthorizedKeys, bare.SSHAuthorizedKeys) || *cluster.VipSubnetID != id ||
		*cluster.StatusReason != reason || !cluster.APISeenAt.Equal(now) {
		t.Errorf("%+v", cluster)
	}
	if !reflect.DeepEqual(gotGroup.Labels, group.Labels) || !reflect.DeepEqual(gotGroup.Taints, group.Taints) {
		t.Errorf("%+v", gotGroup)
	}
	if *gotNode.NodeGroupID != group.ID || !bytes.Equal(gotNode.BootstrapKeyHash, node.BootstrapKeyHash) {
		t.Errorf("%+v", gotNode)
	}
}

// The way to set a value to zero: an update that names its columns.
func TestUpdateToZero(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "a")
	reason := "reason"
	update := func(row Cluster) Cluster {
		t.Helper()
		row.ID = id
		if err := s.db.WithContext(t.Context()).Select("status_reason", "deletion_protection").Updates(&row).Error; err != nil {
			t.Fatal(err)
		}
		var got Cluster
		if err := s.db.WithContext(t.Context()).Take(&got, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := update(Cluster{StatusReason: &reason, DeletionProtection: true})
	if before.StatusReason == nil || !before.DeletionProtection {
		t.Errorf("set: %+v", before)
	}
	after := update(Cluster{})
	if after.StatusReason != nil || after.DeletionProtection || after.Name != "a" {
		t.Errorf("reset: %+v", after)
	}
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Error("updated_at did not move")
	}
}

func (s *Store) addCluster(t *testing.T, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	version := KubernetesVersion{
		Version: "1.37", Status: openapi.KubernetesVersionStatusAvailable, DefaultOS: "rocky-9",
		Images: []KubernetesVersionImage{{OS: "rocky-9", Patch: "1.37.5", TemplateID: id}},
	}
	if err := s.db.WithContext(t.Context()).Clauses(clause.OnConflict{DoNothing: true}).Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	s.insert(t, &Cluster{
		ID: id, ShortID: id.String()[:8], Name: name, KubernetesVersion: "1.37", OS: "rocky-9",
		ControlPlaneReplicas: 1, ControlPlaneCPU: 2, ControlPlaneMemoryGB: 4, ControlPlaneDiskSizeGB: 40,
		VnicProfileID: id, SubnetID: id, ExternalNetworkID: id,
		PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12", Status: openapi.ClusterStatusCREATING,
	})
	return id
}

func TestSecretsAreEncrypted(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	a, b := s.addCluster(t, "a"), s.addCluster(t, "b")
	const value = "-----BEGIN PRIVATE KEY----- hunter2"
	if err := s.SetClusterSecret(t.Context(), a, "ca.key", secret.New("old")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClusterSecret(t.Context(), a, "ca.key", secret.New(value)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ClusterSecret(t.Context(), a, "ca.key"); err != nil || got.Reveal() != value {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := s.ClusterSecret(t.Context(), b, "ca.key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}

	// every row of every table, as a dump has them: bytea is in hex there
	var dump strings.Builder
	for _, table := range s.tables(t) {
		var lines []string
		if err := s.db.WithContext(t.Context()).Table(table + " AS r").Select("row_to_json(r)::text").Scan(&lines).Error; err != nil {
			t.Fatal(err)
		}
		dump.WriteString(strings.Join(lines, "\n"))
	}
	if !strings.Contains(dump.String(), "ca.key") {
		t.Error("the dump has no secrets at all")
	}
	for _, clear := range []string{"hunter2", hex.EncodeToString([]byte("hunter2")), base64.StdEncoding.EncodeToString([]byte(value))} {
		if strings.Contains(dump.String(), clear) {
			t.Errorf("the dump has the secret in the clear: %s", clear)
		}
	}

	// a secret moved to another cluster does not open
	if err := s.db.WithContext(t.Context()).Exec("INSERT INTO cluster_secret SELECT ?, name, value FROM cluster_secret WHERE cluster_id = ?", b, a).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClusterSecret(t.Context(), b, "ca.key"); err == nil {
		t.Error("the secret of another cluster opens")
	}
}

func TestOnlyOneInit(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	a, b := s.addCluster(t, "a"), s.addCluster(t, "b")
	add := func(cluster uuid.UUID, role openapi.NodeRole) error {
		return s.db.WithContext(t.Context()).Create(&Node{
			VMID: uuid.New(), ClusterID: cluster, Name: "n", Role: role, IsInit: true,
			BootstrapState: openapi.NodeBootstrapStateIssued,
		}).Error
	}
	if err := errors.Join(add(a, "control-plane"), add(b, "control-plane")); err != nil {
		t.Error(err)
	}
	if err := add(a, "control-plane"); !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Errorf("a second init in one cluster: %v", err)
	}
	if add(b, "worker") == nil {
		t.Error("a worker with the init role")
	}
}

const testTTL = time.Second

// controller is an instance of the service that competes for the lease.
type controller struct {
	working atomic.Bool
	stop    context.CancelFunc
	stopped chan struct{}
}

func (s *Store) controller(t *testing.T, name string, active *atomic.Int32) *controller {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	c := &controller{stop: cancel, stopped: make(chan struct{})}
	lease := &Lease{Store: s, Logger: logging.Discard(), Holder: name, TTL: testTTL}
	go func() {
		defer close(c.stopped)
		lease.Run(ctx, func(ctx context.Context) {
			if active.Add(1) > 1 {
				t.Error("two active controllers")
			}
			c.working.Store(true)
			<-ctx.Done()
			c.working.Store(false)
			active.Add(-1)
		})
	}()
	t.Cleanup(func() { cancel(); <-c.stopped })
	return c
}

func eventually(t *testing.T, what string, within time.Duration, condition func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !condition() {
		if time.Since(start) > within {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(start)
}

func TestOneActiveController(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	if held, err := s.ControllerActive(t.Context()); held || err != nil {
		t.Errorf("before the first one: %v, %v", held, err)
	}
	var active atomic.Int32
	a := s.controller(t, "a", &active)
	eventually(t, "a is active", testTTL, a.working.Load)
	b := s.controller(t, "b", &active)
	time.Sleep(testTTL * 3 / 2) // longer than the lease: a has to renew it
	if !a.working.Load() || b.working.Load() {
		t.Error("the lease moved without a reason")
	}
	if held, err := s.ControllerActive(t.Context()); !held || err != nil {
		t.Errorf("%v, %v", held, err)
	}
	a.stop()
	<-a.stopped
	// given up, not expired: b asks every fifth of the time
	if took := eventually(t, "b takes over", testTTL, b.working.Load); took > testTTL*3/5 {
		t.Errorf("b took over after %s", took)
	}
}

// An instance cut off from the database stops before another one may start.
func TestLostDatabaseStopsTheController(t *testing.T) {
	t.Parallel()
	schema := newSchema()
	s, other := open(t, schema), open(t, schema)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var active atomic.Int32
	a := s.controller(t, "a", &active)
	eventually(t, "a is active", testTTL, a.working.Load)
	b := other.controller(t, "b", &active)
	s.Close()
	eventually(t, "a stops", testTTL, func() bool { return !a.working.Load() })
	if b.working.Load() {
		t.Error("b started before the lease expired")
	}
	eventually(t, "b takes over", 2*testTTL, b.working.Load)
}
