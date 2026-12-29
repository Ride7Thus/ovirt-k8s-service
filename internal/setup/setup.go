// Package setup prepares the host of the engine, or one of its own, for the service: `ovks-server setup`, which the
// packages install as ovirt-k8s-service-setup. Every command can be run again: it keeps what is
// there and does the rest.
package setup

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// serviceUser is the account the packages make for the service, and its group.
	serviceUser = "ovirt-k8s-service"
	// hostRootEnv tells where the root of the host is when the setup runs in a container.
	hostRootEnv = "OVIRT_K8S_SERVICE_HOST_ROOT"
	command     = "ovirt-k8s-service-setup"
)

const usage = `Usage: ovirt-k8s-service-setup <command> [options]

  host              the addresses, on a host other than the one of the engine
  db --engine       the tables in a schema of the database of the engine
  db --url URL      the tables in another PostgreSQL database
  engine-user       an account of the engine for the service
  provider-ovn      the account for ovirt-provider-ovn
  node-image        the VM image of the nodes as a template, for a version of Kubernetes

ovirt-k8s-service-setup <command> -h shows the options.
`

// Setup has what the commands work with.
type Setup struct {
	// Dir, RunDir and PKIDir are the directories of the service; a container has them at the same
	// place as the host
	Dir, RunDir, PKIDir string
	Environ             []string
	Out                 io.Writer

	// root is where the root of the host is, "" when it is the one of this process
	root string
	// run starts a program of the host
	run func(ctx context.Context, p program) (string, error)
	// ask reads a password from the terminal, or from the input when there is none
	ask func(prompt string) (secret.Text, error)
	// pause is how long to wait before the engine is asked again
	pause time.Duration
}

// New makes the setup of this host.
func New() *Setup {
	s := &Setup{
		Dir: config.DefaultDir, RunDir: config.DefaultRunDir, PKIDir: config.DefaultPKIDir,
		Environ: os.Environ(), Out: os.Stdout, root: strings.TrimRight(os.Getenv(hostRootEnv), "/"),
		pause: 3 * time.Second,
	}
	s.run = s.start
	s.ask = asker(os.Stdin, os.Stderr)
	return s
}

// Run carries out a command.
func (s *Setup) Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(s.Out, usage)
		return errors.New("no command is given")
	}
	flags := flag.NewFlagSet(command+" "+args[0], flag.ContinueOnError)
	flags.SetOutput(s.Out)
	var work func(context.Context) error
	switch args[0] {
	case "host":
		work = s.separateHost(flags)
	case "db":
		work = s.database(flags)
	case "engine-user":
		work = s.engineUser(flags)
	case "provider-ovn":
		work = s.providerOVN(flags)
	case "node-image":
		work = s.nodeImage(flags)
	case "help", "-h", "--help":
		_, err := fmt.Fprint(s.Out, usage)
		return err
	default:
		_, _ = fmt.Fprint(s.Out, usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
	if err := flags.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return work(ctx)
}

func (s *Setup) say(format string, values ...any) {
	_, _ = fmt.Fprintf(s.Out, format+"\n", values...)
}

// ---- the host

// program is a program of the host.
type program struct {
	path  string
	args  []string
	input string
	env   []string
}

func (s *Setup) start(ctx context.Context, p program) (string, error) {
	cmd := exec.CommandContext(ctx, p.path, p.args...) // #nosec G204 -- the paths are constants
	cmd.Dir = "/"
	cmd.Env = append(append([]string{}, s.Environ...), p.env...)
	cmd.Stdin = strings.NewReader(p.input)
	if s.root != "" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: s.root}
	}
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return out.String(), &programError{name: filepath.Base(p.path), err: err, text: strings.TrimSpace(errs.String() + out.String())}
	}
	return out.String(), nil
}

// programError is a program that failed, and what it wrote.
type programError struct {
	name string
	err  error
	text string
}

func (e *programError) Error() string { return fmt.Sprintf("%s: %v: %s", e.name, e.err, e.text) }
func (e *programError) Unwrap() error { return e.err }

// host returns where a file of the host is.
func (s *Setup) host(path string) string { return s.root + path }

// given returns where a file of the host is that the administrator has named; "" stays "".
func (s *Setup) given(path string) (string, error) {
	if path == "" || s.root == "" {
		return path, nil
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s: give the whole path, the setup runs in a container", path)
	}
	return s.host(path), nil
}

func (s *Setup) hostHas(path string) bool {
	_, err := os.Stat(s.host(path))
	return err == nil
}

// ids finds a user of the host: a container has users of its own.
func (s *Setup) ids(name string) (uid, gid int, found bool, err error) {
	data, err := os.ReadFile(s.host("/etc/passwd"))
	if err != nil {
		return 0, 0, false, err
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] != name {
			continue
		}
		uid, err1 := strconv.Atoi(fields[2])
		gid, err2 := strconv.Atoi(fields[3])
		return uid, gid, true, errors.Join(err1, err2)
	}
	return 0, 0, false, nil
}

// ---- the files

// replace writes a file at once: whoever reads it sees the old or the new content.
func replace(path string, content []byte, mode os.FileMode, uid, gid int) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(content); err != nil {
		return err
	}
	if err = f.Chown(uid, gid); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// write makes a file only root changes and only the service reads.
func (s *Setup) write(path, content string) error {
	_, gid, found, err := s.ids(serviceUser)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("there is no user %s: is the package installed?", serviceUser)
	}
	if err := replace(path, []byte(content), 0o640, os.Geteuid(), gid); err != nil {
		return err
	}
	s.say("Wrote %s", path)
	return nil
}

func (s *Setup) conf(name, command string, lines ...string) error {
	return s.write(filepath.Join(s.Dir, "conf.d", name),
		"# Written by ovirt-k8s-service-setup "+command+"\n"+strings.Join(lines, "\n")+"\n")
}

// finish reads the configuration as the service does.
func (s *Setup) finish() error {
	if _, _, err := config.Load(s.Dir, s.RunDir, s.Environ); err != nil {
		return fmt.Errorf("the service would not start with this configuration: %w", err)
	}
	s.say("To use it: systemctl restart ovirt-k8s-service")
	return nil
}

func asker(in *os.File, prompts io.Writer) func(string) (secret.Text, error) {
	lines := bufio.NewReader(in)
	return func(prompt string) (secret.Text, error) {
		if fd := int(in.Fd()); term.IsTerminal(fd) { // #nosec G115 -- a small number
			_, _ = fmt.Fprintf(prompts, "%s: ", prompt)
			answer, err := term.ReadPassword(fd)
			_, _ = fmt.Fprintln(prompts)
			return secret.New(string(answer)), err
		}
		line, err := lines.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return secret.Text{}, err
		}
		return secret.New(strings.TrimRight(line, "\r\n")), nil
	}
}
