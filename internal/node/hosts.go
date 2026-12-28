package node

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

const (
	hostsBegin = "# ovks-node begin"
	hostsEnd   = "# ovks-node end"
)

// withHosts puts the entries into the text of /etc/hosts, instead of the ones put there before.
// They come first: the first line with a name counts.
func withHosts(text string, entries []openapi.HostsEntry) string {
	var b strings.Builder
	b.WriteString(hostsBegin + "\n")
	for _, entry := range entries {
		b.WriteString(entry.IP + " " + strings.Join(entry.Names, " ") + "\n")
	}
	b.WriteString(hostsEnd + "\n")
	inside := false
	for line := range strings.Lines(text) {
		switch strings.TrimSpace(line) {
		case hostsBegin:
			inside = true
		case hostsEnd:
			inside = false
		default:
			if !inside {
				b.WriteString(line)
			}
		}
	}
	return b.String()
}

// setHosts writes into the file that is there: a new one would get another SELinux type, and
// other programs could not read it.
func setHosts(path string, entries []openapi.HostsEntry) error {
	old, err := os.ReadFile(path) // #nosec G304 -- /etc/hosts
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	text := withHosts(string(old), entries)
	if text == string(old) {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644) // #nosec G302 G304 -- everybody reads /etc/hosts
	if err != nil {
		return err
	}
	_, err = file.WriteString(text)
	return errors.Join(err, file.Truncate(int64(len(text))), file.Sync(), file.Close())
}
