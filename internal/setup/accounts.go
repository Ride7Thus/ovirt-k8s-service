package setup

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	aaaTool = "/usr/bin/ovirt-aaa-jdbc-tool"
	// login of the service in the profile internal
	login     = "ovirt-k8s-service"
	principal = login + "@internal"
	provider  = "internal-authz"

	engineConf     = "40-engine.conf"
	engineSecret   = "engine.secret"
	providerConf   = "50-provider-ovn.conf"
	providerSecret = "provider-ovn.secret" // #nosec G101 -- the name of a file

	passwordEnv   = "OVIRT_K8S_SERVICE_NEW_PASSWORD" // #nosec G101 -- the name of a variable
	passwordYears = 10
)

// password reads a file the administrator has named, or asks.
func (s *Setup) password(file, prompt string) (secret.Text, error) {
	if file != "" {
		path, err := s.given(file)
		if err != nil {
			return secret.Text{}, err
		}
		return readPassword(path)
	}
	password, err := s.ask(prompt)
	if err == nil && !password.IsSet() {
		err = errors.New("no password is given")
	}
	return password, err
}

func readPassword(file string) (secret.Text, error) {
	data, err := os.ReadFile(file) // #nosec G304 G703 -- given by the administrator
	if err != nil {
		return secret.Text{}, err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	if line = strings.TrimSpace(line); line == "" {
		return secret.Text{}, fmt.Errorf("the first line of %s is empty", file)
	}
	return secret.New(line), nil
}

// ---- the engine

func (s *Setup) engineUser(flags *flag.FlagSet) func(context.Context) error {
	rotate := flags.Bool("rotate", false, "give the user a new password")
	admin := flags.String("admin-user", "admin@internal", "the administrator who gives the user its role")
	adminPassword := flags.String("admin-password-file", "", "a file with the password of the administrator; it is asked for without")
	roleName := flags.String("role", "SuperUser", "the role of the user on the whole system")
	file := flags.String("password-file", "", "a file with the password of the user, on a host other than the one of the engine; it is asked for without")
	return func(ctx context.Context) error {
		cfg, _, err := config.Read(s.Dir, s.RunDir, s.Environ)
		if err != nil {
			return err
		}
		if cfg.Engine.URL == "" {
			return errors.New("[ENGINE] url is not set, and this is not the host of the engine: " + command + " host sets it")
		}
		if cfg.Engine.Password.IsSet() {
			return errors.New("[ENGINE] password is set: remove it from the configuration, the setup makes a password-file")
		}
		web, err := clients.NewHTTP(cfg.Engine.CAFile, clients.Timeout)
		if err != nil {
			return fmt.Errorf("[ENGINE] ca-file: %w", err)
		}
		path := filepath.Join(s.Dir, engineSecret)
		password, err := s.enginePassword(ctx, path, *file, *rotate)
		if err != nil {
			return err
		}
		client := engine.New(cfg.Engine.URL, principal, password, web)
		if _, _, err := client.SignIn(ctx, principal, password); err != nil {
			return fmt.Errorf("the engine does not let %s in (--rotate gives it a new password): %w", principal, err)
		}
		if !s.hostHas(aaaTool) {
			if err := s.write(path, password.Reveal()+"\n"); err != nil {
				return err
			}
		}
		if err := s.grant(ctx, client, *roleName, func() (*engine.Client, error) {
			password, err := s.password(*adminPassword, "Password of "+*admin)
			return engine.New(cfg.Engine.URL, *admin, password, web), err
		}); err != nil {
			return err
		}
		if err := s.conf(engineConf, "engine-user", "[ENGINE]", "username = "+principal, "password-file = "+path); err != nil {
			return err
		}
		return s.finish()
	}
}

// enginePassword makes the user and its password as far as they are not there. Only the host of the
// engine can do that; elsewhere it takes the password from file, or asks for it.
func (s *Setup) enginePassword(ctx context.Context, path, file string, rotate bool) (secret.Text, error) {
	if !s.hostHas(aaaTool) {
		return s.givenPassword(path, file, rotate)
	}
	if file != "" {
		return secret.Text{}, errors.New("--password-file is for other hosts: on the one of the engine the setup makes the password")
	}
	exists := true
	if _, err := s.run(ctx, program{path: aaaTool, args: []string{"user", "show", login}}); err != nil {
		var failed *programError
		if !errors.As(err, &failed) || !strings.Contains(failed.text, "not found") {
			return secret.Text{}, err
		}
		exists = false
	}
	if !exists {
		if _, err := s.run(ctx, program{path: aaaTool, args: []string{
			"user", "add", login, "--attribute=firstName=oVirt", "--attribute=lastName=Kubernetes Service",
		}}); err != nil {
			return secret.Text{}, err
		}
		s.say("Added the user %s", principal)
	}
	if exists && !rotate {
		password, err := readPassword(path)
		if !errors.Is(err, fs.ErrNotExist) {
			return password, err
		}
	}

	// capitals, digits, small letters and a sign: the engine may ask for all of them
	password := secret.New(rand.Text() + "-" + strings.ToLower(rand.Text()))
	// written first: a password that is set and not known would be of no use
	next := path + ".new"
	if err := s.write(next, password.Reveal()+"\n"); err != nil {
		return secret.Text{}, err
	}
	until := time.Now().UTC().AddDate(passwordYears, 0, 0)
	if _, err := s.run(ctx, program{
		path: aaaTool,
		args: []string{"user", "password-reset", login, "--password=env:" + passwordEnv, "--password-valid-to=" + until.Format("2006-01-02 15:04:05Z")},
		env:  []string{passwordEnv + "=" + password.Reveal()},
	}); err != nil {
		_ = os.Remove(next)
		return secret.Text{}, err
	}
	if err := os.Rename(next, path); err != nil {
		return secret.Text{}, err
	}
	s.say("The password of %s is in %s, valid until %s", principal, path, until.Format(time.DateOnly))
	return password, nil
}

// givenPassword is for a user the administrator makes on the host of the engine.
func (s *Setup) givenPassword(path, file string, rotate bool) (secret.Text, error) {
	if file == "" && !rotate {
		password, err := readPassword(path)
		if !errors.Is(err, fs.ErrNotExist) {
			return password, err
		}
	}
	if file == "" {
		s.say("There is no %s here. On the host of the engine, as root, run", aaaTool)
		if !rotate {
			s.say("  ovirt-aaa-jdbc-tool user add %s --attribute=firstName=oVirt --attribute=lastName='Kubernetes Service'", login)
		}
		s.say("  ovirt-aaa-jdbc-tool user password-reset %s --password-valid-to='%s'", login,
			time.Now().UTC().AddDate(passwordYears, 0, 0).Format("2006-01-02 15:04:05Z"))
	}
	return s.password(file, "The password "+principal+" got there")
}

// grant gives the service its role, as an administrator, unless it has it.
func (s *Setup) grant(ctx context.Context, client *engine.Client, roleName string, administrator func() (*engine.Client, error)) error {
	named := func(r engine.Role) bool { return r.Name == roleName }
	if user, err := client.Self(ctx); err == nil {
		if roles, err := client.SystemRoles(ctx, user.ID); err == nil && slices.ContainsFunc(roles, named) {
			return nil
		}
	}
	admin, err := administrator()
	if err != nil {
		return err
	}
	roles, err := admin.Roles(ctx)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(roles, named)
	if at < 0 {
		return fmt.Errorf("the engine has no role %q", roleName)
	}
	users, err := admin.Users(ctx)
	if err != nil {
		return err
	}
	name := login + "@" + provider
	var user engine.User
	if i := slices.IndexFunc(users, func(u engine.User) bool { return u.Name == name }); i >= 0 {
		user = users[i]
	} else if user, err = admin.AddUser(ctx, name, provider); err != nil {
		return err
	}
	has, err := admin.SystemRoles(ctx, user.ID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(has, named) {
		if err := admin.GrantSystemRole(ctx, user.ID, roles[at].ID); err != nil {
			return err
		}
		s.say("Gave %s the role %s", principal, roleName)
	}
	return nil
}

// ---- ovirt-provider-ovn

func (s *Setup) providerOVN(flags *flag.FlagSet) func(context.Context) error {
	username := flags.String("username", "admin@internal", "an account that may change the networks: by default ovirt-provider-ovn lets only this one")
	file := flags.String("password-file", "", "a file with its password; it is asked for without")
	return func(ctx context.Context) error {
		cfg, _, err := config.Read(s.Dir, s.RunDir, s.Environ)
		if err != nil {
			return err
		}
		if cfg.ProviderOVN.KeystoneURL == "" {
			return errors.New("[PROVIDER_OVN] keystone-url is not set, and this is not the host of the engine: " + command + " host sets it")
		}
		if cfg.ProviderOVN.Password.IsSet() {
			return errors.New("[PROVIDER_OVN] password is set: remove it from the configuration, the setup makes a password-file")
		}
		if strings.ContainsAny(*username, "\r\n") || *username == "" {
			return errors.New("--username is not a user name")
		}
		web, err := clients.NewHTTP(cfg.Engine.CAFile, clients.Timeout)
		if err != nil {
			return fmt.Errorf("[ENGINE] ca-file: %w", err)
		}
		password, err := s.password(*file, "Password of "+*username)
		if err != nil {
			return err
		}
		if err := ovn.New(cfg.ProviderOVN.KeystoneURL, *username, password, web).Check(ctx); err != nil {
			return fmt.Errorf("ovirt-provider-ovn does not take the account: %w", err)
		}
		path := filepath.Join(s.Dir, providerSecret)
		if err := s.write(path, password.Reveal()+"\n"); err != nil {
			return err
		}
		if err := s.conf(providerConf, "provider-ovn", "[PROVIDER_OVN]", "username = "+*username, "password-file = "+path); err != nil {
			return err
		}
		return s.finish()
	}
}
