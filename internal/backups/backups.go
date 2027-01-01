// Package backups copies the data of the clusters (etcd) to files of the service: compressed, and
// encrypted with the key of the secrets, because it has the secrets of the users.
package backups

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// timeout is for one backup: 8 GiB at some 10 MB/s
	timeout = 15 * time.Minute
	// atOnce is how many clusters are backed up at the same time
	atOnce = 4
	// again is after how long a failed one is tried again
	again = 5 * time.Minute
)

// Source writes all data of a cluster and returns its size; *kube.Cluster does.
type Source interface {
	Ready(ctx context.Context) error
	Snapshot(ctx context.Context, w io.Writer) (int64, error)
}

// Service makes the backups.
type Service struct {
	Store    *store.Store
	Settings config.Backups
	Logger   *logrus.Logger
	// Connect makes the client of the API of a cluster
	Connect func(endpoint string, authorities *pki.Bundle) (Source, error)

	now func() time.Time
	// every is how often the clusters are looked at
	every time.Duration
}

// New makes the service.
func New(database *store.Store, settings config.Backups, logger *logrus.Logger) *Service {
	return &Service{
		Store: database, Settings: settings, Logger: logger,
		Connect: func(endpoint string, authorities *pki.Bundle) (Source, error) {
			return kube.Connect(endpoint, authorities)
		},
		now: time.Now, every: 5 * time.Second,
	}
}

// Enabled tells whether backups are made without a user asking for them.
func (s *Service) Enabled() bool { return s.Settings.Every > 0 }

// Run makes the backups that are asked for or due, until ctx is done.
func (s *Service) Run(ctx context.Context) {
	var (
		all   sync.WaitGroup
		mu    sync.Mutex
		tried = map[uuid.UUID]time.Time{}
		slots = make(chan struct{}, atOnce)
	)
	defer all.Wait()
	ticker := time.NewTicker(s.every)
	defer ticker.Stop()
	for {
		clusters, err := s.Store.Clusters(ctx)
		if err != nil && ctx.Err() == nil {
			s.Logger.WithError(err).Warn("the clusters cannot be read")
		}
		for i := range clusters {
			cluster := &clusters[i]
			row, err := s.next(ctx, cluster)
			if err != nil {
				if ctx.Err() == nil {
					s.Logger.WithError(err).WithField("cluster", cluster.ID).Warn("the backups of a cluster cannot be read")
				}
				continue
			}
			if row == nil {
				continue
			}
			mu.Lock()
			last, seen := tried[row.ID]
			wait := seen && (last.IsZero() || s.now().Sub(last) < again)
			if !wait {
				// zero while it is at work
				tried[row.ID] = time.Time{}
			}
			mu.Unlock()
			if wait {
				continue
			}
			all.Go(func() {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
					return
				}
				failed := s.take(ctx, cluster, row)
				mu.Lock()
				defer mu.Unlock()
				if failed.IsZero() {
					delete(tried, row.ID)
				} else {
					tried[row.ID] = failed
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// next returns the backup of a cluster to make now, or nil.
func (s *Service) next(ctx context.Context, cluster *store.Cluster) (*store.Backup, error) {
	if cluster.Status != openapi.ClusterStatusACTIVE && cluster.Status != openapi.ClusterStatusUPDATING {
		return nil, nil
	}
	rows, err := s.Store.Backups(ctx, cluster.ID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Status == openapi.BackupStatusCREATING {
			return &rows[i], nil
		}
	}
	if !s.Enabled() || cluster.Status != openapi.ClusterStatusACTIVE || len(rows) > 0 && s.now().Sub(rows[0].CreatedAt) < s.Settings.Every {
		return nil, nil
	}
	row, err := s.Store.AddBackup(ctx, cluster.ID, openapi.BackupReasonSchedule, "")
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNotActive) || errors.Is(err, store.ErrClusterClosed) {
		return nil, nil
	}
	return row, err
}

// take makes a backup and stores how that went. It returns when it has failed, zero when it has not.
func (s *Service) take(ctx context.Context, cluster *store.Cluster, row *store.Backup) time.Time {
	log := s.Logger.WithFields(logrus.Fields{"cluster": cluster.ID, "name": cluster.Name, "backup": row.ID})
	// the row was read before it was taken: made once more meanwhile, a finished backup would lose its file
	row, err := s.Store.Backup(ctx, cluster.ID, row.ID)
	if err == nil && row.Status != openapi.BackupStatusCREATING {
		err = store.ErrNotFound
	}
	if err == nil {
		err = s.make(ctx, cluster, row)
	}
	if err == nil {
		log.WithField("bytes", *row.SizeBytes).Info("the cluster is backed up")
		if err := s.prune(ctx, cluster.ID); err != nil {
			log.WithError(err).Warn("old backups cannot be deleted")
		}
		return time.Time{}
	}
	if ctx.Err() != nil || errors.Is(err, store.ErrNotFound) {
		return time.Time{}
	}
	failed := s.now()
	log.WithError(err).Warn("the cluster cannot be backed up")
	if row == nil {
		return failed
	}
	if err := s.Store.SetBackupProblem(ctx, row, describe(err)); err != nil && ctx.Err() == nil {
		log.WithError(err).Warn("the problem of a backup cannot be stored")
	}
	return failed
}

// Problem is a reason users read.
type Problem struct {
	Text string
	Err  error
}

func (p *Problem) Error() string { return p.Text + ": " + p.Err.Error() }

func (p *Problem) Unwrap() error { return p.Err }

func describe(err error) string {
	var problem *Problem
	if errors.As(err, &problem) {
		return problem.Text
	}
	if text := clients.Describe(err); text != "" {
		return text
	}
	return "an internal error, see the log of the service"
}

func (s *Service) make(ctx context.Context, cluster *store.Cluster, row *store.Backup) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if cluster.Endpoint == nil {
		return fmt.Errorf("the cluster %s has no endpoint", cluster.ID)
	}
	authorities, err := pki.Load(ctx, s.Store, cluster.ID)
	if err != nil {
		return err
	}
	api, err := s.Connect(*cluster.Endpoint, authorities)
	if err != nil {
		return err
	}
	if err := api.Ready(ctx); err != nil {
		return &Problem{"the API of the cluster does not answer", err}
	}
	path := s.path(cluster.ID, row.ID)
	if err := s.write(ctx, path, api, row); err != nil {
		return err
	}
	if err := s.Store.SetBackupDone(ctx, row, s.now().UTC().Truncate(time.Microsecond)); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (s *Service) directory(cluster uuid.UUID) string {
	return filepath.Join(s.Settings.Directory, cluster.String())
}

func (s *Service) path(cluster, id uuid.UUID) string {
	return filepath.Join(s.directory(cluster), id.String()+".snapshot")
}

// place is what the file is sealed for.
func place(cluster, id uuid.UUID) []string { return []string{"backup", cluster.String(), id.String()} }

// write puts the whole file there at once, or nothing.
func (s *Service) write(ctx context.Context, path string, api Source, row *store.Backup) (err error) {
	broken := func(err error) error {
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			return &Problem{"there is no space left in " + s.Settings.Directory, err}
		}
		return &Problem{"the file cannot be written in " + s.Settings.Directory + ". The log of the service tells why", err}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return broken(err)
	}
	file, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- a file of this service
	if err != nil {
		return broken(err)
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	disk := &watched{to: file}
	sealed, err := s.Store.Keys().Writer(disk, place(row.ClusterID, row.ID)...)
	if err != nil {
		return broken(err)
	}
	packed, _ := gzip.NewWriterLevel(sealed, gzip.BestSpeed) // the level is a valid one
	sum := sha256.New()
	size, err := api.Snapshot(ctx, io.MultiWriter(packed, sum))
	if err == nil {
		err = errors.Join(packed.Close(), sealed.Close())
	}
	if disk.err != nil {
		return broken(disk.err)
	}
	if err != nil {
		return &Problem{"etcd gives no snapshot", err}
	}
	if err := errors.Join(file.Sync(), file.Close(), os.Rename(file.Name(), path)); err != nil {
		return broken(err)
	}
	row.DataBytes, row.SHA256, row.SizeBytes = &size, sum.Sum(nil), &disk.size
	return nil
}

// watched tells the errors of the disk from the ones of etcd.
type watched struct {
	to   io.Writer
	size int64
	err  error
}

func (w *watched) Write(data []byte) (int, error) {
	n, err := w.to.Write(data)
	w.size += int64(n)
	if err != nil {
		w.err = err
	}
	return n, err
}

// Open returns the data of a backup. All of it is right only when io.EOF comes.
func (s *Service) Open(row *store.Backup) (io.ReadCloser, error) {
	file, err := os.Open(s.path(row.ClusterID, row.ID)) // #nosec G304 -- a file of this service
	if err != nil {
		return nil, err
	}
	sealed, err := s.Store.Keys().Reader(file, place(row.ClusterID, row.ID)...)
	if err == nil {
		var data *gzip.Reader
		if data, err = gzip.NewReader(sealed); err == nil {
			return struct {
				io.Reader
				io.Closer
			}{data, file}, nil
		}
	}
	return nil, errors.Join(err, file.Close())
}

// prune deletes the oldest ones of a cluster when it has too many.
func (s *Service) prune(ctx context.Context, cluster uuid.UUID) error {
	rows, err := s.Store.Backups(ctx, cluster)
	if err != nil {
		return err
	}
	kept := 0
	for i := range rows {
		if rows[i].Status != openapi.BackupStatusAVAILABLE {
			continue
		}
		if kept++; kept <= s.Settings.Keep {
			continue
		}
		if err := s.remove(ctx, &rows[i], ""); err != nil && !errors.Is(err, store.ErrInUse) {
			return err
		}
	}
	return nil
}

// Delete deletes a backup for a user. store.ErrNotFound: there is none.
func (s *Service) Delete(ctx context.Context, cluster, id uuid.UUID, user string) error {
	row, err := s.Store.Backup(ctx, cluster, id)
	if err != nil {
		return err
	}
	return s.remove(ctx, row, user)
}

// remove takes the row first: it tells whether the backup is needed.
func (s *Service) remove(ctx context.Context, row *store.Backup, user string) error {
	if err := s.Store.RemoveBackup(ctx, row, user); err != nil {
		return err
	}
	if err := os.Remove(s.path(row.ClusterID, row.ID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Forget deletes the files of a cluster that is being deleted: without its keys they are of no use.
func (s *Service) Forget(cluster uuid.UUID) error { return os.RemoveAll(s.directory(cluster)) }
