package setup

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/controller"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	engineDatabaseFile = "/etc/ovirt-engine/engine.conf.d/10-setup-database.conf"
	databaseConf       = "10-database.conf"
	// role is the PostgreSQL role of the service, and the schema of its tables
	role = "ovirt_k8s_service"
)

func (s *Setup) database(flags *flag.FlagSet) func(context.Context) error {
	engine := flags.Bool("engine", false, "a schema of its own in the database of the engine")
	address := flags.String("url", "", "postgresql://<user>@<host>:<port>/<database>; the password is asked for when it has none")
	schema := flags.String("schema", role, "the schema of the tables, with --url")
	return func(ctx context.Context) error {
		if *engine == (*address != "") {
			return errors.New("give --engine or --url")
		}
		if !*engine {
			return s.otherDatabase(ctx, *address, *schema)
		}
		if *schema != role {
			return errors.New("--schema goes with --url")
		}
		return s.engineDatabase(ctx)
	}
}

func (s *Setup) otherDatabase(ctx context.Context, address, schema string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.Scheme != "postgresql" && u.Scheme != "postgres" {
		// the address may have a password
		return errors.New("--url is not postgresql://<user>@<host>:<port>/<database>")
	}
	if _, set := u.User.Password(); !set {
		password, err := s.ask("Password of the database user " + u.User.Username() + " (empty: none)")
		if err != nil {
			return err
		}
		if password.IsSet() {
			u.User = url.UserPassword(u.User.Username(), password.Reveal())
		}
	}
	// checked before anything is written
	if _, err := store.HasSecrets(ctx, secret.New(u.String()), schema); err != nil {
		return err
	}
	if err := s.databaseConf(u, schema); err != nil {
		return err
	}
	return s.tables(ctx)
}

func (s *Setup) databaseConf(u *url.URL, schema string) error {
	return s.conf(databaseConf, "db", "[DATABASE]", "url = "+u.String(), "schema = "+schema)
}

// tables makes the key and the tables with the configuration as it is now.
func (s *Setup) tables(ctx context.Context) error {
	cfg, _, err := config.Read(s.Dir, s.RunDir, s.Environ)
	if err != nil {
		return err
	}
	if err := s.secretKey(ctx, cfg.Database); err != nil {
		return err
	}
	keys, err := seal.Load(cfg.Database.SecretKeyFile)
	if err != nil {
		return err
	}
	database, err := store.Open(ctx, cfg.Database.URL, cfg.Database.Schema, keys)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		return err
	}
	// makes the secret of the messages of autoscaling; one that is there shows that the key fits
	if _, err := database.ServiceSecret(ctx, controller.WebhookSecret); err != nil {
		return fmt.Errorf("%s is not the key of this database: %w", cfg.Database.SecretKeyFile, err)
	}
	s.say("The tables are in the schema %s", cfg.Database.Schema)
	return s.finish()
}

// secretKey makes the key file if there is none. A lost key is never replaced: the clusters could
// not be managed any more, and nobody would know why.
func (s *Setup) secretKey(ctx context.Context, cfg config.Database) error {
	if _, err := os.Stat(cfg.SecretKeyFile); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lost, err := store.HasSecrets(ctx, cfg.URL, cfg.Schema)
	if err != nil {
		return err
	}
	if lost {
		return fmt.Errorf("the database has secrets encrypted with a key that is not in %s: "+
			"restore the file from its copy", cfg.SecretKeyFile)
	}
	uid, gid, found, err := s.ids(serviceUser)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("there is no user %s: is the package installed?", serviceUser)
	}
	if err := replace(cfg.SecretKeyFile, seal.NewFile(), 0o600, uid, gid); err != nil {
		return err
	}
	s.say("Wrote %s\nKeep a copy of it: it is not in the backups of engine-backup, and without it "+
		"the clusters cannot be managed", cfg.SecretKeyFile)
	return nil
}

// ---- the database of the engine

// engineDatabase is what engine-setup wrote about its database.
type engineDatabase struct {
	host, port, user, name string
	secured, verified      bool
}

var assignment = regexp.MustCompile(`(?m)^\s*ENGINE_DB_(\w+)="(.*)"\s*$`)

func parseEngineDatabase(text string) (engineDatabase, error) {
	values := map[string]string{"PORT": "5432"}
	for _, m := range assignment.FindAllStringSubmatch(text, -1) {
		values[m[1]] = unescape(m[2])
	}
	for _, name := range []string{"HOST", "USER", "DATABASE"} {
		if values[name] == "" {
			return engineDatabase{}, fmt.Errorf("%s has no ENGINE_DB_%s", engineDatabaseFile, name)
		}
	}
	if _, err := strconv.ParseUint(values["PORT"], 10, 16); err != nil {
		return engineDatabase{}, fmt.Errorf("%s: ENGINE_DB_PORT is not a port", engineDatabaseFile)
	}
	return engineDatabase{
		host: values["HOST"], port: values["PORT"], user: values["USER"], name: values["DATABASE"],
		secured:  strings.EqualFold(values["SECURED"], "true"),
		verified: strings.EqualFold(values["SECURED_VALIDATION"], "true"),
	}, nil
}

// unescape removes the backslashes engine-setup puts before some characters.
func unescape(value string) string {
	var b strings.Builder
	escaped := false
	for _, r := range value {
		if r == '\\' && !escaped {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(r)
	}
	return b.String()
}

func (d engineDatabase) url(password string) *url.URL {
	u := &url.URL{Scheme: "postgresql", User: url.UserPassword(role, password), Host: net.JoinHostPort(d.host, d.port), Path: "/" + d.name}
	switch {
	case d.secured && d.verified:
		u.RawQuery = "sslmode=verify-full"
	case d.secured:
		u.RawQuery = "sslmode=require"
	}
	return u
}

// provision makes the role and its schema. The user of the engine becomes a member of the role:
// engine-backup dumps the whole database as that user and gives the tables their owners back. After
// a restore without owners the last block does that.
const provision = `DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '@role@') THEN
        CREATE ROLE @role@;
    END IF;
END
$$;
ALTER ROLE @role@ LOGIN PASSWORD @password@;
GRANT CONNECT ON DATABASE @database@ TO @role@;
CREATE SCHEMA IF NOT EXISTS @role@ AUTHORIZATION @role@;
ALTER SCHEMA @role@ OWNER TO @role@;
REVOKE ALL ON SCHEMA @role@ FROM PUBLIC;
GRANT @role@ TO @engine@;
DO $$
DECLARE
    item record;
BEGIN
    FOR item IN
        SELECT c.relname, c.relkind FROM pg_class c
        WHERE c.relnamespace = '@role@'::regnamespace AND c.relkind IN ('r', 'p', 'S')
          AND c.relowner <> '@role@'::regrole
          AND NOT EXISTS (SELECT FROM pg_depend d
                          WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND c.relkind = 'S' AND d.deptype IN ('a', 'i'))
    LOOP
        EXECUTE format('ALTER %s @role@.%I OWNER TO @role@',
                       CASE item.relkind WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END, item.relname);
    END LOOP;
END
$$;
`

func (d engineDatabase) provision(password string) string {
	return strings.NewReplacer("@role@", role, "@password@", "'"+password+"'",
		"@database@", pgx.Identifier{d.name}.Sanitize(), "@engine@", pgx.Identifier{d.user}.Sanitize()).Replace(provision)
}

func (s *Setup) engineDatabase(ctx context.Context) error {
	data, err := os.ReadFile(s.host(engineDatabaseFile))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("there is no %s: this is not the host of the engine. Use --url for another database", engineDatabaseFile)
	}
	if err != nil {
		return err
	}
	db, err := parseEngineDatabase(string(data))
	if err != nil {
		return err
	}
	password := s.rolePassword()
	sql := db.provision(password)
	local, err := s.localServer(db)
	if err != nil {
		return err
	}
	if local {
		if err := s.provisionLocal(ctx, db, sql, password); err != nil {
			return err
		}
	}
	if err := s.databaseConf(db.url(password), role); err != nil {
		return err
	}
	if !local {
		// a host that is not there would take minutes
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if _, err := store.HasSecrets(ctx, secret.New(db.url(password).String()), role); err != nil {
			s.say("\nThe database %s is on %s. An administrator of that server (postgres) has to run the SQL below in this "+
				"database, and pg_hba.conf has to let %s in with a password, like %s. The SQL has that password in it:\n\n%s",
				db.name, db.host, role, db.user, sql)
			return fmt.Errorf("the database is not prepared yet, run this command again after that: %w", err)
		}
	}
	return s.tables(ctx)
}

// rolePassword returns the password a former run set, or a new one.
func (s *Setup) rolePassword() string {
	if cfg, _, err := config.Read(s.Dir, s.RunDir, nil); err == nil {
		if u, err := url.Parse(cfg.Database.URL.Reveal()); err == nil && u.User.Username() == role {
			// only what is safe between the quotes of the SQL, as the ones made here are
			if password, _ := u.User.Password(); plain.MatchString(password) {
				return password
			}
		}
	}
	return rand.Text()
}

var plain = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// localServer tells whether the database is on this host, where the user postgres may do anything.
func (s *Setup) localServer(db engineDatabase) (bool, error) {
	if !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, db.host) {
		return false, nil
	}
	_, _, found, err := s.ids("postgres")
	return found && s.hostHas("/run/postgresql/.s.PGSQL."+db.port), err
}

func (s *Setup) psql(ctx context.Context, db engineDatabase, sql string) (string, error) {
	out, err := s.run(ctx, program{
		path: "/usr/sbin/runuser",
		args: []string{"-u", "postgres", "--", "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-p", db.port, "-d", db.name},
		// not in the arguments, which everybody on the host can see
		input: sql,
	})
	return strings.TrimSpace(out), err
}

func (s *Setup) provisionLocal(ctx context.Context, db engineDatabase, sql, password string) error {
	if _, err := s.psql(ctx, db, sql); err != nil {
		// PostgreSQL shows the statement that failed
		return errors.New(strings.ReplaceAll(err.Error(), password, "***"))
	}
	path, err := s.psql(ctx, db, "SHOW hba_file;")
	if err != nil {
		return err
	}
	info, err := os.Stat(s.host(path))
	if err != nil {
		return err
	}
	before, err := os.ReadFile(s.host(path))
	if err != nil {
		return err
	}
	after, changed := letIn(string(before), db)
	if !changed {
		return nil
	}
	uid, gid, _, err := s.ids("postgres")
	if err != nil {
		return err
	}
	if err := replace(s.host(path), []byte(after), info.Mode().Perm(), uid, gid); err != nil {
		return err
	}
	s.say("Added %s to %s", role, path)
	_, err = s.psql(ctx, db, "SELECT pg_reload_conf();")
	return err
}

// letIn adds the role to pg_hba.conf with the method of the user of the engine, before the other
// lines for connections over the network: the first one that fits counts.
func letIn(text string, db engineDatabase) (string, bool) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	method, first := "scram-sha-256", len(lines)
	for i, line := range lines {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.HasPrefix(fields[0], "host") {
			continue
		}
		first = min(first, i)
		if fields[1] != db.name {
			continue
		}
		switch fields[2] {
		case role:
			return text, false
		case db.user:
			method = fields[4]
		}
	}
	var ours []string
	for _, address := range []string{"0.0.0.0/0", "::0/0"} {
		ours = append(ours, fmt.Sprintf("host    %-15s %-20s %-23s %s", db.name, role, address, method))
	}
	return strings.Join(slices.Insert(lines, first, ours...), "\n") + "\n", true
}
