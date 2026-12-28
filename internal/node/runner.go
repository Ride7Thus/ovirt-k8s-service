package node

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/redact"
)

// maxOutput is what is kept of the output of a program.
const maxOutput = 1 << 20

// runner runs the programs of this VM and shows their lines in w as they come.
func runner(w io.Writer) Runner {
	return func(ctx context.Context, name string, args ...string) (string, error) {
		lines := &lineWriter{w: w}
		command := exec.CommandContext(ctx, name, args...) // #nosec G204 -- kubeadm and systemctl
		command.Stdout, command.Stderr = lines, lines
		command.WaitDelay = 10 * time.Second
		err := command.Run()
		lines.flush()
		if err != nil {
			err = fmt.Errorf("%s: %w", name, err)
		}
		return lines.all.String(), err
	}
}

// lineWriter passes on whole lines, without the secrets in them, and keeps the end of the text.
type lineWriter struct {
	w    io.Writer
	line []byte
	all  bytes.Buffer
}

func (l *lineWriter) Write(data []byte) (int, error) {
	if over := l.all.Len() + len(data) - maxOutput; over > 0 {
		l.all.Next(over)
	}
	l.all.Write(data)
	l.line = append(l.line, data...)
	for {
		end := bytes.IndexByte(l.line, '\n')
		if end < 0 {
			return len(data), nil
		}
		_, _ = io.WriteString(l.w, redact.Text(string(l.line[:end+1])))
		l.line = l.line[end+1:]
	}
}

func (l *lineWriter) flush() {
	if len(l.line) > 0 {
		_, _ = l.Write([]byte("\n"))
	}
}
