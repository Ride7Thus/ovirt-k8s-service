// Package store keeps the state of the service in PostgreSQL. The queries go through GORM
// with the models of models.go; the tables come from the migrations.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// ErrNotFound tells that there is no such row.
var ErrNotFound = errors.New("not found")

//go:embed migrations/*.sql
var migrations embed.FS

var validSchema = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// a table is named as its model: Cluster is cluster, not clusters
var namingStrategy = schema.NamingStrategy{SingularTable: true}

// Store is the database of the service.
type Store struct {
	pool   *sql.DB
	db     *gorm.DB
	schema string
	keys   *seal.Keys

	// ThinClusterMax is how many workers a cluster with one control plane node can have; 0: any number.
	// To be set before the first use
	ThinClusterMax int32
	// BackUpFirst: a cluster is backed up before an upgrade. To be set before the first use
	BackUpFirst bool
}

// Open connects to the database. The tables are in a schema of their own, so that the database
// may be the one of the engine.
func Open(ctx context.Context, url secret.Text, schemaName string, keys *seal.Keys) (*Store, error) {
	if !url.IsSet() {
		return nil, errors.New("[DATABASE] url is not set")
	}
	if !validSchema.MatchString(schemaName) {
		return nil, errors.New("[DATABASE] schema must be lowercase letters, digits and '_'")
	}
	config, err := pgx.ParseConfig(url.Reveal())
	if err != nil {
		// the error itself may show a part of the URL
		return nil, errors.New("[DATABASE] url is not a PostgreSQL URL: postgresql://<user>:<password>@<host>/<database>")
	}
	config.RuntimeParams["search_path"] = schemaName
	config.RuntimeParams["application_name"] = "ovirt-k8s-service"
	pool := stdlib.OpenDB(*config)
	// more than one: migrate holds one connection and works on another
	pool.SetMaxOpenConns(10)
	pool.SetMaxIdleConns(4)
	pool.SetConnMaxLifetime(time.Hour)
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("the database: %w", err)
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		NamingStrategy: namingStrategy,
		// every error is returned; the log of GORM would show the values of the queries
		Logger: logger.Discard,
		// what the database keeps
		NowFunc: func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) },
		// gorm.ErrDuplicatedKey instead of a code of PostgreSQL
		TranslateError:       true,
		DisableAutomaticPing: true,
	})
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("the database: %w", err)
	}
	return &Store{pool: pool, db: db, schema: schemaName, keys: keys}, nil
}

// Close closes the connections.
func (s *Store) Close() { _ = s.pool.Close() }

// Migrate brings the tables to the version of this service. Instances that start together do it
// one after another.
func (s *Store) Migrate(ctx context.Context) error {
	return s.migrate(ctx, func(p *goose.Provider) error {
		current, target, err := p.GetVersions(ctx)
		if err != nil {
			return err
		}
		if current > target {
			return fmt.Errorf("the tables are of a newer version of the service (%d, this one knows %d): "+
				"install that version or restore a backup", current, target)
		}
		_, err = p.Up(ctx)
		return err
	})
}

// HasSecrets tells whether there are encrypted secrets in the database: they are lost without the
// key they were encrypted with.
func HasSecrets(ctx context.Context, url secret.Text, schemaName string) (bool, error) {
	s, err := Open(ctx, url, schemaName, nil)
	if err != nil {
		return false, err
	}
	defer s.Close()
	for _, table := range []any{&clusterSecret{}, &serviceSecret{}} {
		if !s.db.WithContext(ctx).Migrator().HasTable(table) {
			continue
		}
		var count int64
		if err := s.db.WithContext(ctx).Model(table).Count(&count).Error; err != nil {
			return false, fmt.Errorf("the secrets in the database: %w", err)
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) migrate(ctx context.Context, action func(*goose.Provider) error) error {
	conn, err := s.pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("the database: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtext($1))", "ovirt-k8s-service/"+s.schema); err != nil {
		return fmt.Errorf("the lock of the migrations: %w", err)
	}
	// without the lock the connection must not go back to the pool as if nothing had happened
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock_all()"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	// CREATE SCHEMA IF NOT EXISTS needs the right to create one even when it is there
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NOT NULL", s.schema).Scan(&exists); err != nil {
		return fmt.Errorf("the schema %s: %w", s.schema, err)
	}
	if !exists {
		if _, err := conn.ExecContext(ctx, "CREATE SCHEMA "+pgx.Identifier{s.schema}.Sanitize()); err != nil {
			return fmt.Errorf("the schema %s: %w", s.schema, err)
		}
	}

	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, s.pool, files)
	if err != nil {
		return fmt.Errorf("the migrations: %w", err)
	}
	if err := action(provider); err != nil {
		return fmt.Errorf("the migrations: %w", err)
	}
	return nil
}

// SetClusterSecret stores a secret of a cluster, encrypted.
func (s *Store) SetClusterSecret(ctx context.Context, cluster uuid.UUID, name string, value secret.Text) error {
	row := clusterSecret{
		ClusterID: cluster, Name: name,
		Value: s.keys.Seal([]byte(value.Reveal()), "cluster_secret", cluster.String(), name),
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "cluster_id"}, {Name: "name"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
	}).Create(&row).Error
}

// AddClusterSecret stores a secret of a cluster, encrypted, unless there is one with this name
// already. It returns the one that is stored.
func (s *Store) AddClusterSecret(ctx context.Context, cluster uuid.UUID, name string, value secret.Text) (secret.Text, error) {
	row := clusterSecret{
		ClusterID: cluster, Name: name,
		Value: s.keys.Seal([]byte(value.Reveal()), "cluster_secret", cluster.String(), name),
	}
	if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return secret.Text{}, err
	}
	return s.ClusterSecret(ctx, cluster, name)
}

// ServiceSecret returns a random secret of the service itself. The first call makes it.
func (s *Store) ServiceSecret(ctx context.Context, name string) (secret.Text, error) {
	return s.ServiceValue(ctx, name, func() (secret.Text, error) { return secret.New(rand.Text() + rand.Text()), nil })
}

// ServiceValue returns a secret of the service itself. The first call stores what create returns; when
// two make it at once, both get the same.
func (s *Store) ServiceValue(ctx context.Context, name string, create func() (secret.Text, error)) (secret.Text, error) {
	db := s.db.WithContext(ctx)
	var stored serviceSecret
	err := db.Where("name = ?", name).Take(&stored).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		made, makeErr := create()
		if makeErr != nil {
			return secret.Text{}, makeErr
		}
		row := serviceSecret{Name: name, Value: s.keys.Seal([]byte(made.Reveal()), "service_secret", name)}
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return secret.Text{}, err
		}
		err = db.Where("name = ?", name).Take(&stored).Error
	}
	if err != nil {
		return secret.Text{}, err
	}
	value, err := s.keys.Open(stored.Value, "service_secret", name)
	return secret.New(string(value)), err
}

// ClusterSecret returns a secret of a cluster, or ErrNotFound.
func (s *Store) ClusterSecret(ctx context.Context, cluster uuid.UUID, name string) (secret.Text, error) {
	var row clusterSecret
	err := s.db.WithContext(ctx).Where("cluster_id = ? AND name = ?", cluster, name).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return secret.Text{}, ErrNotFound
	}
	if err != nil {
		return secret.Text{}, err
	}
	value, err := s.keys.Open(row.Value, "cluster_secret", cluster.String(), name)
	if err != nil {
		return secret.Text{}, err
	}
	return secret.New(string(value)), nil
}
