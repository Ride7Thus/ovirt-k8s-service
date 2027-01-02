// Package link is the way from the service to the Kubernetes API of a cluster that no rule of the
// network closes: a control plane VM opens a connection to the service and keeps it, and the service
// reaches the API of this VM through it. Nothing else of the VM can be reached.
package link

import (
	"bufio"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sirupsen/logrus"
)

const (
	// Path is where the service takes the connections, with the id of the cluster
	Path = "/link/v1/clusters/"
	// Audience and Account are what the token of a control plane VM is for. The VM signs it with the
	// key of the service accounts, which the other nodes do not have.
	Audience = "ovks-link"
	Account  = "system:serviceaccount:kube-system:ovks-link"

	protocol   = "ovks-link/1"
	nodeHeader = "Ovks-Node"

	// keepAlive is how often each side asks the other whether it is there
	keepAlive = 15 * time.Second
	// answerTimeout is how long the other side has for an answer
	answerTimeout = 10 * time.Second
)

// the first byte the VM sends in a stream tells whether its API has taken the connection
const (
	connected byte = iota
	refused
)

func settings(logger *logrus.Logger) *yamux.Config {
	config := yamux.DefaultConfig()
	config.KeepAliveInterval = keepAlive
	config.ConnectionWriteTimeout = answerTimeout
	config.StreamOpenTimeout = 2 * answerTimeout
	config.LogOutput = nil
	config.Logger = quiet{logger}
	return config
}

// quiet keeps what yamux says for the debug level: an end of a connection is logged here already.
type quiet struct{ logger *logrus.Logger }

func (q quiet) Print(v ...any)            { q.logger.Debug(v...) }
func (q quiet) Printf(f string, v ...any) { q.logger.Debugf(f, v...) }
func (q quiet) Println(v ...any)          { q.logger.Debugln(v...) }

// buffered is a connection of which a reader has taken the beginning.
type buffered struct {
	net.Conn
	reader *bufio.Reader
}

func (b buffered) Read(p []byte) (int, error) { return b.reader.Read(p) }

// join copies both ways until both have ended, or one has failed.
func join(a, b net.Conn) {
	done := make(chan error, 2)
	one := func(to, from net.Conn) {
		_, err := io.Copy(to, from)
		if err == nil {
			// the other direction may have more
			if half, ok := to.(interface{ CloseWrite() error }); ok {
				err = half.CloseWrite()
			} else {
				err = io.EOF
			}
		}
		done <- err
	}
	go one(a, b)
	go one(b, a)
	if err := <-done; err == nil {
		<-done
	}
	_ = a.Close()
	_ = b.Close()
}
