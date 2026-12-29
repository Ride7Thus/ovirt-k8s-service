package enginelog_test

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/enginelog"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
)

type world struct {
	db     *storetest.DB
	engine *fake.Engine
	sender *enginelog.Sender
	logs   *strings.Builder
}

func start(t *testing.T) *world {
	t.Helper()
	w := &world{db: storetest.New(t), engine: fake.NewEngine(t), logs: &strings.Builder{}}
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	logger := logrus.New()
	logger.SetOutput(io.MultiWriter(w.logs, t.Output()))
	w.sender = &enginelog.Sender{
		Store: w.db.Store, Engine: engine.New(w.engine.URL, fake.Username, fake.Password, web), Logger: logger,
	}
	return w
}

// left returns how many events wait.
func (w *world) left(t *testing.T) int {
	t.Helper()
	rows, err := w.db.EngineEvents(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func (w *world) event(t *testing.T, cluster uuid.UUID, message string) {
	t.Helper()
	if err := w.db.AddEvent(t.Context(), store.Event{
		ClusterID: cluster, Type: openapi.EventTypeNormal, Reason: "Test", Message: message,
	}); err != nil {
		t.Fatal(err)
	}
}

func (w *world) descriptions() []string {
	var list []string
	for _, e := range w.engine.Events() {
		list = append(list, e.Description)
	}
	return list
}

func TestWhatTheEngineGets(t *testing.T) {
	t.Parallel()
	w := start(t)
	cluster := w.db.AddCluster(t, "prod")
	home, vm, user := uuid.New(), uuid.New(), "admin@internal"
	cluster.OvirtClusterID = &home
	w.db.Save(t, cluster)
	at := time.Now().Add(-time.Hour).UTC()
	for _, e := range []store.Event{
		{Type: openapi.EventTypeNormal, Reason: "KubeconfigIssued", Message: "a kubeconfig", UserName: &user, Time: at},
		{Type: openapi.EventTypeWarning, Reason: "NodeNotReady", Message: "a node", ResourceID: new(vm.String())},
		{Type: openapi.EventTypeWarning, Reason: "NodeGroupDegraded", Message: "a group", ResourceID: new(uuid.NewString())},
		{Type: openapi.EventTypeWarning, Reason: "ClusterFailed", Message: "failed"},
		{Type: openapi.EventTypeWarning, Reason: "NodeIdentityRejected", Message: "two keys", ResourceID: new(vm.String())},
	} {
		e.ClusterID = cluster.ID
		if err := w.db.AddEvent(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.sender.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := w.engine.Events()
	want := []struct{ severity, description, vm, cluster string }{
		{"normal", "Kubernetes cluster prod: a kubeconfig (admin@internal), at " + at.Format("2006-01-02 15:04") + " UTC", "", home.String()},
		{"warning", "Kubernetes cluster prod: a node", vm.String(), home.String()},
		{"warning", "Kubernetes cluster prod: a group", "", home.String()},
		{"error", "Kubernetes cluster prod: failed", "", home.String()},
		{"alert", "Kubernetes cluster prod: two keys", vm.String(), home.String()},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, e := range got {
		if e.Severity != want[i].severity || e.Description != want[i].description || e.VM.ID != want[i].vm ||
			e.Cluster.ID != want[i].cluster || e.Origin != "ovirt-k8s-service" {
			t.Errorf("%+v, want %+v", e, want[i])
		}
	}
	if left := w.left(t); left != 0 {
		t.Errorf("%d are left", left)
	}
}

// Every event comes once and in its order, whatever the engine does.
func TestTheEngineFails(t *testing.T) {
	t.Parallel()
	w := start(t)
	cluster := w.db.AddCluster(t, "prod").ID
	for _, message := range []string{"1", "2", "3"} {
		w.event(t, cluster, message)
	}
	for name, fault := range map[string]fake.Fault{
		"down": fake.Status(503), "cut": fake.Cut(), "carried out": fake.Cut().After(), "refused token": fake.Status(403),
	} {
		w.engine.Fail("addEvent", fault)
		if err := w.sender.Send(t.Context()); err == nil {
			t.Errorf("%s: no error", name)
		}
		if w.left(t) == 0 {
			t.Errorf("%s: nothing waits", name)
		}
	}
	// the sign-in is refused: that is no answer about the event
	w.engine.ExpireTokens()
	w.engine.Fail("signIn", fake.Status(400))
	if err := w.sender.Send(t.Context()); err == nil || w.left(t) != 3 {
		t.Errorf("no sign-in: %v, %d wait", err, w.left(t))
	}
	if err := w.sender.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{"Kubernetes cluster prod: 1", "Kubernetes cluster prod: 2", "Kubernetes cluster prod: 3"}
	if got := w.descriptions(); !slices.Equal(got, want) || w.left(t) != 0 {
		t.Errorf("%q, %d wait", got, w.left(t))
	}
	if strings.Contains(w.logs.String(), "does not take") {
		t.Errorf("the second try of an event it has: %s", w.logs)
	}
}

func TestEventsNobodyTakes(t *testing.T) {
	t.Parallel()
	w := start(t)
	cluster := w.db.AddCluster(t, "prod").ID
	w.event(t, cluster, "refused")
	w.event(t, cluster, "good")
	w.engine.Fail("addEvent", fake.Status(400))
	if err := w.sender.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := w.descriptions(); !slices.Equal(got, []string{"Kubernetes cluster prod: good"}) || !strings.Contains(w.logs.String(), "does not take") {
		t.Errorf("%q, log %s", got, w.logs)
	}

	w.event(t, cluster, "old")
	if err := w.db.Rows.WithContext(t.Context()).Exec("UPDATE engine_event SET time = now() - interval '8 days'").Error; err != nil {
		t.Fatal(err)
	}
	if err := w.sender.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := w.descriptions(); len(got) != 1 || w.left(t) != 0 || !strings.Contains(w.logs.String(), "given up") {
		t.Errorf("%q, %d wait, log %s", got, w.left(t), w.logs)
	}
}

func TestMoreThanABatch(t *testing.T) {
	t.Parallel()
	w := start(t)
	cluster := w.db.AddCluster(t, "prod").ID
	for range 205 {
		w.event(t, cluster, "one of many")
	}
	if err := w.sender.Send(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := len(w.engine.Events()); got != 205 || w.left(t) != 0 {
		t.Errorf("%d events, %d wait", got, w.left(t))
	}
}
