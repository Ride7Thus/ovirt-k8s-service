package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type testSetup struct {
	*Setup
	out     bytes.Buffer
	answers []secret.Text
	ran     []program
}

// newSetup makes a host in a directory, with the user of the service and what engine-setup writes.
func newSetup(t *testing.T, environ ...string) *testSetup {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "etc", serviceUser)
	s := &testSetup{}
	s.Setup = &Setup{
		Dir: dir, RunDir: filepath.Join(root, "run"), PKIDir: filepath.Join(root, "pki"), Environ: environ, Out: &s.out, root: root,
		ask: func(prompt string) (secret.Text, error) {
			if len(s.answers) == 0 {
				return secret.Text{}, errors.New("asked for " + prompt)
			}
			answer := s.answers[0]
			s.answers = s.answers[1:]
			return answer, nil
		},
	}
	put(t, filepath.Join(root, "etc/passwd"), fmt.Sprintf("root:x:0:0::/root:/bin/sh\n%[1]s:x:%[2]d:%[3]d::/:/sbin/nologin\npostgres:x:%[2]d:%[3]d::/:/bin/sh\n",
		serviceUser, os.Getuid(), os.Getgid()))
	for _, d := range []string{filepath.Join(dir, "conf.d"), s.PKIDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { // #nosec G703
		t.Fatal(err)
	}
}

func (s *testSetup) load(t *testing.T) *config.Config {
	t.Helper()
	c, warnings, err := config.Load(s.Dir, s.RunDir, s.Environ)
	if err != nil || len(warnings) > 0 {
		t.Fatal(err, warnings)
	}
	return c
}

func mode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s has the mode %o", path, got)
	}
}

func TestCommands(t *testing.T) {
	for _, c := range []struct {
		args string
		fail string
	}{
		{"", "no command"},
		{"help", ""},
		{"db -h", ""},
		{"all", "unknown command"},
		{"db", "--engine or --url"},
		{"db --engine --url postgresql://a@b/c", "--engine or --url"},
		{"db --engine --schema other", "--schema goes with --url"},
		{"db --engine", "not the host of the engine"},
		{"db --url mysql://user:hunter2@b/c", "is not postgresql://"},
		{"host", "--engine-url and --engine-ca-file"},
		{"host --engine-url http://engine.example.com/ovirt-engine --engine-ca-file x", "is not https://"},
		{"host --engine-url https://engine.example.com --engine-ca-file x", "is not https://"},
		{"host --engine-url https://engine.example.com/ovirt-engine --engine-ca-file x --public-host ovks", "no full name"},
		{"engine-user now", "unexpected argument"},
		{"engine-user", "[ENGINE] url is not set"},
		{"provider-ovn", "[PROVIDER_OVN] keystone-url is not set"},
	} {
		err := newSetup(t).Run(t.Context(), strings.Fields(c.args))
		if (err == nil) != (c.fail == "") || err != nil && (!strings.Contains(err.Error(), c.fail) || strings.Contains(err.Error(), "hunter2")) {
			t.Errorf("%s: %v", c.args, err)
		}
	}
}

// aaa is ovirt-aaa-jdbc-tool for the fake engine.
func (s *testSetup) aaa(server *fake.Engine) func(context.Context, program) (string, error) {
	exists := false
	return func(_ context.Context, p program) (string, error) {
		s.ran = append(s.ran, p)
		if p.path != aaaTool || p.args[2] != login {
			return "", fmt.Errorf("unexpected %v", p)
		}
		switch p.args[1] {
		case "show":
			if !exists {
				return "", &programError{name: "ovirt-aaa-jdbc-tool", err: errors.New("exit status 1"), text: "user ovirt-k8s-service not found"}
			}
		case "add":
			exists = true
		case "password-reset":
			password, _ := strings.CutPrefix(p.env[0], passwordEnv+"=")
			server.AddLogin(principal, password)
		}
		return "", nil
	}
}

func TestEngineUser(t *testing.T) {
	server := fake.NewEngine(t)
	s := newSetup(t, "OVIRT_K8S_SERVICE__ENGINE__URL="+server.URL)
	put(t, s.host(aaaTool), "")
	s.run = s.aaa(server)

	// a wrong password of the administrator: the next run goes on from there
	s.answers = []secret.Text{secret.New("wrong")}
	if err := s.Run(t.Context(), []string{"engine-user"}); err == nil || !strings.Contains(err.Error(), "Cannot authenticate") {
		t.Fatalf("wrong password: %v", err)
	}
	s.answers = []secret.Text{fake.Password}
	run := func(args ...string) string {
		t.Helper()
		s.out.Reset()
		if err := s.Run(t.Context(), append([]string{"engine-user", "--admin-user", fake.Username}, args...)); err != nil {
			t.Fatal(err)
		}
		c := s.load(t)
		if c.Engine.Username != principal {
			t.Errorf("the user is %s", c.Engine.Username)
		}
		return c.Engine.Password.Reveal()
	}
	first := run()
	if !strings.Contains(s.out.String(), "the role SuperUser") {
		t.Error(s.out.String())
	}
	mode(t, filepath.Join(s.Dir, engineSecret), 0o640)
	mode(t, filepath.Join(s.Dir, "conf.d", engineConf), 0o640)
	// the user has its role now, so no administrator is needed
	if again := run(); again != first {
		t.Error("the password has changed")
	}
	if rotated := run("--rotate"); rotated == first {
		t.Error("the password has not changed")
	}
	// a lost file
	if err := os.Remove(filepath.Join(s.Dir, engineSecret)); err != nil {
		t.Fatal(err)
	}
	last := run()
	for _, p := range s.ran {
		if strings.Contains(strings.Join(p.args, " "), last) {
			t.Error("the password is in the arguments")
		}
	}
	if strings.Contains(s.out.String(), last) {
		t.Error("the password is shown")
	}

	put(t, filepath.Join(s.Dir, "conf.d", "99-local.conf"), "[ENGINE]\npassword = x\n")
	if err := s.Run(t.Context(), []string{"engine-user"}); err == nil || !strings.Contains(err.Error(), "password is set") {
		t.Errorf("with a password: %v", err)
	}
}

func TestEngineUserFailures(t *testing.T) {
	server := fake.NewEngine(t)
	s := newSetup(t, "OVIRT_K8S_SERVICE__ENGINE__URL="+server.URL)
	if err := s.Run(t.Context(), []string{"engine-user", "--admin-user", fake.Username}); err == nil || !strings.Contains(err.Error(), "asked for The password") ||
		!strings.Contains(s.out.String(), "user add "+login) {
		t.Errorf("no tool: %v\n%s", err, s.out.String())
	}
	put(t, s.host(aaaTool), "")
	s.run = s.aaa(server)
	s.answers = []secret.Text{fake.Password}
	err := s.Run(t.Context(), []string{"engine-user", "--admin-user", fake.Username, "--role", "None"})
	if err == nil || !strings.Contains(err.Error(), `no role "None"`) {
		t.Errorf("unknown role: %v", err)
	}
	works := s.run
	s.run = func(ctx context.Context, p program) (string, error) {
		if p.args[1] == "password-reset" {
			return "", errors.New("no database")
		}
		return works(ctx, p)
	}
	before := s.read(t, engineSecret)
	if err := s.Run(t.Context(), []string{"engine-user", "--rotate"}); err == nil {
		t.Error("a password that is not set is taken")
	}
	if s.read(t, engineSecret) != before {
		t.Error("the password in use is lost")
	}
}

func (s *testSetup) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestProviderOVN(t *testing.T) {
	provider := fake.NewOVN(t)
	s := newSetup(t, "OVIRT_K8S_SERVICE__PROVIDER_OVN__KEYSTONE_URL="+provider.Keystone())
	args := []string{"provider-ovn", "--username", fake.Username}
	s.answers = []secret.Text{secret.New("wrong"), {}, fake.Password}
	for range 2 {
		if err := s.Run(t.Context(), args); err == nil {
			t.Error("a wrong password is taken")
		}
	}
	if err := s.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	username, password := s.load(t).ProviderAccount()
	if username != fake.Username || password != fake.Password {
		t.Errorf("the account is %s", username)
	}
	mode(t, filepath.Join(s.Dir, providerSecret), 0o640)
}

const engineDatabaseConf = `ENGINE_DB_HOST="localhost"
ENGINE_DB_PORT="5432"
ENGINE_DB_USER="engine"
ENGINE_DB_PASSWORD="a\\b\:c"
ENGINE_DB_DATABASE="engine"
ENGINE_DB_SECURED="False"
ENGINE_DB_SECURED_VALIDATION="False"
ENGINE_DB_DRIVER="org.postgresql.Driver"
ENGINE_DB_URL="jdbc:postgresql://${ENGINE_DB_HOST}:${ENGINE_DB_PORT}/${ENGINE_DB_DATABASE}?sslfactory=org.postgresql.ssl.NonValidatingFactory"
`

func TestEngineDatabaseFile(t *testing.T) {
	db, err := parseEngineDatabase(engineDatabaseConf)
	if err != nil || db != (engineDatabase{host: "localhost", port: "5432", user: "engine", name: "engine"}) {
		t.Errorf("%+v, %v", db, err)
	}
	if got := db.url("pw").String(); got != "postgresql://ovirt_k8s_service:pw@localhost:5432/engine" {
		t.Error(got)
	}
	secured := strings.NewReplacer(`"localhost"`, `"db.example"`, `"False"`, `"True"`).Replace(engineDatabaseConf)
	db, err = parseEngineDatabase(secured)
	if err != nil || db.url("pw").String() != "postgresql://ovirt_k8s_service:pw@db.example:5432/engine?sslmode=verify-full" {
		t.Errorf("%+v, %v", db, err)
	}
	if _, err := parseEngineDatabase("ENGINE_DB_HOST=\"x\"\n"); err == nil {
		t.Error("a file without a user is taken")
	}
}

func TestLetIn(t *testing.T) {
	db := engineDatabase{user: "engine", name: "engine"}
	before := `# comment
local   all             all                                     peer
host    engine          engine          0.0.0.0/0               md5
host    engine          engine          ::0/0                   md5
host    all             all             127.0.0.1/32            ident
`
	after, changed := letIn(before, db)
	want := `# comment
local   all             all                                     peer
host    engine          ovirt_k8s_service    0.0.0.0/0               md5
host    engine          ovirt_k8s_service    ::0/0                   md5
host    engine          engine          0.0.0.0/0               md5
`
	if !changed || !strings.HasPrefix(after, want) || !strings.HasSuffix(after, "ident\n") {
		t.Error(after)
	}
	if again, changed := letIn(after, db); changed || again != after {
		t.Error("added twice")
	}
	if after, _ := letIn("local all all peer\n", db); !strings.HasSuffix(after, "scram-sha-256\n") {
		t.Error(after)
	}
}

const databaseEnv = "OVKS_TEST_DATABASE_URL"

// psqlOf runs the SQL the setup gives to psql.
func (s *testSetup) psqlOf(t *testing.T, hba string) func(context.Context, program) (string, error) {
	return func(ctx context.Context, p program) (string, error) {
		s.ran = append(s.ran, p)
		if p.path != "/usr/sbin/runuser" {
			return "", fmt.Errorf("unexpected %v", p)
		}
		if p.input == "SHOW hba_file;" {
			return hba + "\n", nil
		}
		connection, err := pgx.Connect(ctx, os.Getenv(databaseEnv))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close(ctx) }()
		_, err = connection.PgConn().Exec(ctx, p.input).ReadAll()
		return "", err
	}
}

func TestDatabaseOfTheEngine(t *testing.T) {
	if os.Getenv(databaseEnv) == "" {
		t.Skip(databaseEnv + " is not set: run make test-db")
	}
	connection, err := pgx.Connect(t.Context(), os.Getenv(databaseEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close(context.Background()) }()
	execute := func(sql string) {
		t.Helper()
		if _, err := connection.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	execute("CREATE ROLE engine LOGIN")

	s := newSetup(t)
	key := filepath.Join(s.PKIDir, "secret.key")
	s.Environ = []string{"OVIRT_K8S_SERVICE__DATABASE__SECRET_KEY_FILE=" + key}
	put(t, s.host(engineDatabaseFile), strings.Replace(engineDatabaseConf, `DATABASE="engine"`, `DATABASE="postgres"`, 1))
	put(t, s.host("/run/postgresql/.s.PGSQL.5432"), "")
	put(t, s.host("/data/pg_hba.conf"), "host all all 127.0.0.1/32 ident\n")
	s.run = s.psqlOf(t, "/data/pg_hba.conf")
	run := func() error { return s.Run(t.Context(), []string{"db", "--engine"}) }

	if err := run(); err != nil {
		t.Fatal(err)
	}
	mode(t, key, 0o600)
	mode(t, filepath.Join(s.Dir, "conf.d", databaseConf), 0o640)
	if hba, err := os.ReadFile(s.host("/data/pg_hba.conf")); err != nil || !strings.HasPrefix(string(hba), "host    postgres        ovirt_k8s_service") {
		t.Errorf("%s %v", hba, err)
	}
	written, address := s.read(t, "conf.d/"+databaseConf), s.load(t).Database.URL.Reveal()
	if strings.Contains(s.out.String(), address) {
		t.Error("the password is shown")
	}

	// as after a restore of a backup without owners
	execute("ALTER TABLE ovirt_k8s_service.cluster OWNER TO engine")
	if err := run(); err != nil {
		t.Fatalf("again: %v", err)
	}
	if s.read(t, "conf.d/"+databaseConf) != written {
		t.Error("the password has changed")
	}
	var foreign int
	if err := connection.QueryRow(t.Context(), `SELECT count(*) FROM pg_class
		WHERE relnamespace = 'ovirt_k8s_service'::regnamespace AND relowner <> 'ovirt_k8s_service'::regrole`).Scan(&foreign); err != nil || foreign != 0 {
		t.Errorf("%d tables of others, %v", foreign, err)
	}

	// another key, then none: neither may be taken for good
	kept, err := os.ReadFile(key) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}
	put(t, key, "1 "+strings.Repeat("A", 43)+"=\n")
	if err := run(); err == nil || !strings.Contains(err.Error(), "is not the key of this database") {
		t.Errorf("another key: %v", err)
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "restore the file from its copy") {
		t.Errorf("a lost key: %v", err)
	}
	if _, err := os.Stat(key); err == nil {
		t.Error("a lost key is replaced")
	}
	put(t, key, string(kept))
	if err := run(); err != nil {
		t.Errorf("with the key back: %v", err)
	}

	// a server elsewhere is prepared by its administrator
	s.ran = nil
	put(t, s.host(engineDatabaseFile), strings.Replace(engineDatabaseConf, "localhost", "192.0.2.1", 1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.out.Reset()
	if err := s.Run(ctx, []string{"db", "--engine"}); err == nil || !strings.Contains(s.out.String(), "CREATE SCHEMA") || len(s.ran) != 0 {
		t.Errorf("a server elsewhere: %v\n%s", err, s.out.String())
	}
}

func TestOtherDatabase(t *testing.T) {
	address := os.Getenv(databaseEnv)
	if address == "" {
		t.Skip(databaseEnv + " is not set: run make test-db")
	}
	s := newSetup(t)
	s.Environ = []string{"OVIRT_K8S_SERVICE__DATABASE__SECRET_KEY_FILE=" + filepath.Join(s.PKIDir, "secret.key")}
	s.answers = []secret.Text{secret.New("p w")}
	if err := s.Run(t.Context(), []string{"db", "--url", address, "--schema", "setup_other"}); err != nil {
		t.Fatal(err)
	}
	if c := s.load(t); c.Database.Schema != "setup_other" || !strings.Contains(c.Database.URL.Reveal(), "postgres:p%20w@") {
		t.Errorf("%+v", c.Database)
	}
}
