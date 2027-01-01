package backups

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
)

const user = "admin@internal"

// world has one cluster, whose API gives data.
type world struct {
	*Service
	db      *storetest.DB
	cluster *store.Cluster

	mu    sync.Mutex
	data  []byte
	down  bool
	fails bool
	ahead time.Duration
}

func (w *world) Ready(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down {
		return errors.New("connection refused")
	}
	return nil
}

func (w *world) Snapshot(_ context.Context, to io.Writer) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := to.Write(w.data)
	if w.fails {
		err = errors.New("the member is gone")
	}
	return int64(n), err
}

func (w *world) set(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
}

func start(t *testing.T, keep int) *world {
	t.Helper()
	w := &world{db: storetest.New(t), data: bytes.Repeat([]byte("a secret of a user "), 10000)}
	w.cluster = w.db.AddCluster(t, "prod")
	template := uuid.New()
	w.cluster.Status, w.cluster.TemplateID = openapi.ClusterStatusACTIVE, &template
	w.db.Save(t, w.cluster)
	if _, err := pki.Ensure(t.Context(), w.db.Store, w.cluster.ID); err != nil {
		t.Fatal(err)
	}
	w.Service = New(w.db.Store, config.Backups{Directory: filepath.Join(t.TempDir(), "backups"), Every: time.Hour, Keep: keep}, logging.Discard())
	w.Connect = func(string, *pki.Bundle) (Source, error) { return w, nil }
	w.now = func() time.Time {
		w.mu.Lock()
		defer w.mu.Unlock()
		return time.Now().Add(w.ahead)
	}
	w.every = 10 * time.Millisecond
	return w
}

func (w *world) run(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
}

func (w *world) rows(t *testing.T) []store.Backup {
	t.Helper()
	rows, err := w.db.Backups(t.Context(), w.cluster.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (w *world) until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for range 1000 {
		if is() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("not %s: %+v", what, w.rows(t))
}

func (w *world) files(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(w.directory(w.cluster.ID))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// made waits until a cluster has some backups and none is under way.
func (w *world) made(t *testing.T, count int) []store.Backup {
	t.Helper()
	var rows []store.Backup
	w.until(t, "made", func() bool {
		rows = w.rows(t)
		return len(rows) == count && !slices.ContainsFunc(rows, func(b store.Backup) bool { return b.Status != openapi.BackupStatusAVAILABLE })
	})
	return rows
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	w := start(t, 2)
	w.run(t)
	first := w.made(t, 1)[0]
	if first.Reason != openapi.BackupReasonSchedule || first.UserName != nil || first.Patch != "1.37.4" || first.TemplateID != *w.cluster.TemplateID ||
		*first.DataBytes != int64(len(w.data)) || first.FinishedAt == nil {
		t.Errorf("%+v", first)
	}
	path := w.path(w.cluster.ID, first.ID)
	file, err := os.ReadFile(path) // #nosec G304 -- of this test
	if err != nil || int64(len(file)) != *first.SizeBytes || len(file) > len(w.data)/2 || bytes.Contains(file, []byte("secret")) {
		t.Errorf("%d bytes of %d: %v", len(file), len(w.data), err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", info.Mode(), err)
	}
	data, err := w.Open(&first)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(data); err != nil || !bytes.Equal(got, w.data) || data.Close() != nil {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	// it does not open as another one
	if _, err := w.Open(&store.Backup{ID: first.ID, ClusterID: uuid.New()}); err == nil {
		t.Error("of another cluster")
	}

	// the oldest ones go
	ids := []uuid.UUID{first.ID}
	for range 3 {
		if err := w.db.Rows.Exec("UPDATE backup SET created_at = created_at - interval '61 minutes'").Error; err != nil {
			t.Fatal(err)
		}
		w.until(t, "another one", func() bool {
			rows := w.rows(t)
			return !slices.Contains(ids, rows[0].ID) && rows[0].Status == openapi.BackupStatusAVAILABLE && len(rows) <= 2
		})
		ids = append(ids, w.rows(t)[0].ID)
	}
	if files := w.files(t); len(files) != 2 {
		t.Error(files)
	}
	if events := w.db.Events(t, w.cluster.ID); len(events) > 0 {
		t.Errorf("nobody has to know: %v", events)
	}
}

func TestProblems(t *testing.T) {
	t.Parallel()
	w := start(t, 5)
	w.down = true
	w.run(t)
	reason := func(want string) {
		t.Helper()
		w.until(t, "told: "+want, func() bool {
			rows := w.rows(t)
			return len(rows) == 1 && rows[0].StatusReason != nil && strings.Contains(*rows[0].StatusReason, want)
		})
	}
	reason("does not answer")
	w.set(func() { w.down, w.fails, w.ahead = false, true, again+time.Minute })
	reason("etcd gives no snapshot")
	if files := w.files(t); len(files) > 0 {
		t.Errorf("a part of one: %v", files)
	}
	w.set(func() { w.fails, w.ahead = false, 3*again })
	w.made(t, 1)
	if events := w.db.Events(t, w.cluster.ID); !slices.Equal(events, []string{"BackupFailed", "BackupFailed", "BackupCreated"}) {
		t.Error(events)
	}
}

func TestDirectoryIsNoDirectory(t *testing.T) {
	t.Parallel()
	w := start(t, 5)
	if err := os.WriteFile(w.Settings.Directory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.run(t)
	w.until(t, "told", func() bool {
		rows := w.rows(t)
		return len(rows) == 1 && rows[0].StatusReason != nil && strings.Contains(*rows[0].StatusReason, "the file cannot be written")
	})
}

// The loop may have read a backup just before it was finished.
func TestFinishedMeanwhile(t *testing.T) {
	t.Parallel()
	w := start(t, 5)
	w.Settings.Every = 0
	row, err := w.db.AddBackup(t.Context(), w.cluster.ID, openapi.BackupReasonUser, user)
	if err != nil {
		t.Fatal(err)
	}
	old := *row
	for range 2 {
		again := old
		if failed := w.take(t.Context(), w.cluster, &again); !failed.IsZero() {
			t.Error("failed")
		}
	}
	data, err := w.Open(&w.made(t, 1)[0])
	if err != nil {
		t.Fatalf("the file is gone: %v", err)
	}
	_ = data.Close()
	if files := w.files(t); len(files) != 1 {
		t.Error(files)
	}
}

func TestUsers(t *testing.T) {
	t.Parallel()
	w := start(t, 5)
	w.Settings.Every = 0
	w.run(t)
	time.Sleep(10 * w.every)
	if rows := w.rows(t); len(rows) > 0 {
		t.Errorf("nobody has asked: %+v", rows)
	}
	asked, err := w.db.AddBackup(t.Context(), w.cluster.ID, openapi.BackupReasonUser, user)
	if err != nil {
		t.Fatal(err)
	}
	if row := w.made(t, 1)[0]; row.ID != asked.ID || row.UserName == nil || *row.UserName != user {
		t.Errorf("%+v", row)
	}
	if err := w.Delete(t.Context(), w.cluster.ID, uuid.New(), user); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
	}
	if err := w.Delete(t.Context(), w.cluster.ID, asked.ID, user); err != nil || len(w.rows(t)) > 0 || len(w.files(t)) > 0 {
		t.Errorf("%v %v", err, w.files(t))
	}
	if events := w.db.Events(t, w.cluster.ID); !slices.Equal(events, []string{"BackupCreated", "BackupDeleted"}) {
		t.Error(events)
	}
	if err := w.Forget(w.cluster.ID); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(w.directory(w.cluster.ID)); !os.IsNotExist(err) {
		t.Error(err)
	}
}
