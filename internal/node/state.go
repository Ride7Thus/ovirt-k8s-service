package node

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// pointer is what cloud-init writes: where the service is, and who this VM is.
type pointer struct {
	Server string `json:"server"`
	// Address is where Server is, host:port: no DNS server knows its name. "": it is where the name leads
	Address       string    `json:"address"`
	VMID          uuid.UUID `json:"vm_id"`
	InstanceToken string    `json:"instance_token"`
}

// state is what has to survive a reboot.
type state struct {
	// Key shows the service that it is the same VM that asks again
	Key string `json:"bootstrap_key"`
	// Action and Attempts are of kubeadm: it was started that often. Written before each start.
	Action   openapi.BootstrapAction `json:"action,omitempty"`
	Attempts int                     `json:"attempts,omitempty"`
	// LastError is of the attempt before; empty when it was interrupted
	LastError string `json:"last_error,omitempty"`
	// Joined: kubeadm is done, and nothing may undo it any more
	Joined     bool                 `json:"joined,omitempty"`
	HostsAfter []openapi.HostsEntry `json:"hosts_after,omitempty"`
	// Failed is why the node gave up; Reported, that the service knows
	Failed   *failure `json:"failed,omitempty"`
	Reported bool     `json:"reported,omitempty"`
}

type failure struct {
	Step    string `json:"step"`
	Message string `json:"message"`
}

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path) // #nosec G304 -- the files of this program
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		// the error of json could quote the token
		return fmt.Errorf("%s is not the JSON it should be", path)
	}
	return nil
}

func (a *Agent) load() (*state, error) {
	var s state
	err := readJSON(a.statePath(), &s)
	if err == nil && s.Key == "" {
		return nil, fmt.Errorf("%s has no bootstrap key", a.statePath())
	}
	if errors.Is(err, fs.ErrNotExist) {
		s.Key = rand.Text() + rand.Text()
		err = a.save(&s)
	}
	return &s, err
}

func (a *Agent) save(s *state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFile(a.statePath(), data, 0o600)
}

func (a *Agent) statePath() string { return filepath.Join(a.path(stateDir), "state.json") }

// writeFile puts a whole file in place, or leaves the old one: also when the power goes.
func writeFile(path string, data []byte, mode fs.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(data)
	if err = errors.Join(err, file.Chmod(mode), file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncDirectory(directory)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path) // #nosec G304 -- the directories of this program
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
