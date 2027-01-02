package link

import (
	"bufio"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// tokenTTL is long enough for clocks that are not the same
	tokenTTL = 5 * time.Minute
	// firstPause and longestPause are between two tries to connect
	firstPause   = time.Second
	longestPause = 30 * time.Second
)

// Client is the side of a control plane VM.
type Client struct {
	// Address is where the service is reached, host:port; Name is the one its certificate is for
	Address, Name string
	// Authorities are the ones the certificate of the service is from, and no others
	Authorities *x509.CertPool
	Cluster     uuid.UUID
	Node        string
	// KeyFile has the key of the service accounts of the cluster
	KeyFile string
	// API is the address of the Kubernetes API of this VM, host:port
	API    string
	Logger *logrus.Logger

	// pause is the first one, for the tests
	pause time.Duration
}

// Run keeps a connection to the service until ctx is done.
func (c *Client) Run(ctx context.Context) {
	first := c.pause
	if first == 0 {
		first = firstPause
	}
	pause := first
	for ctx.Err() == nil {
		started := time.Now()
		err := c.once(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > longestPause {
			pause = first
		}
		// not all clusters at the same time after a restart of the service
		wait := pause/2 + mathrand.N(pause/2+1) // #nosec G404 -- no secret
		c.Logger.WithError(err).WithField("again_in", wait.Round(time.Millisecond).String()).Warn("not connected to the service")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		pause = min(2*pause, longestPause)
	}
}

// once connects and serves until the connection ends.
func (c *Client) once(ctx context.Context) error {
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	session, err := yamux.Server(conn, settings(c.Logger))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = session.Close() })()
	defer func() { _ = session.Close() }()
	c.Logger.WithField("address", c.Address).Info("connected to the service")
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return err
		}
		go c.serve(ctx, stream)
	}
}

// serve joins a stream with the API of this VM. The service has no say in the address.
func (c *Client) serve(ctx context.Context, stream *yamux.Stream) {
	dialer := net.Dialer{Timeout: answerTimeout / 2}
	api, err := dialer.DialContext(ctx, "tcp", c.API)
	if err != nil {
		c.Logger.WithError(err).Debug("the API of this VM")
		_, _ = stream.Write([]byte{refused})
		_ = stream.Close()
		return
	}
	if _, err := stream.Write([]byte{connected}); err != nil {
		_ = api.Close()
		_ = stream.Close()
		return
	}
	join(api, stream)
}

func (c *Client) connect(ctx context.Context) (net.Conn, error) {
	token, err := c.token(time.Now())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*answerTimeout)
	defer cancel()
	dialer := tls.Dialer{Config: &tls.Config{
		ServerName: c.Name, RootCAs: c.Authorities, MinVersion: tls.VersionTLS12,
		// a connection of HTTP/2 cannot be taken over
		NextProtos: []string{"http/1.1"},
	}}
	conn, err := dialer.DialContext(ctx, "tcp", c.Address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	upgraded, err := c.upgrade(ctx, conn, token)
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return upgraded, nil
}

func (c *Client) upgrade(ctx context.Context, conn net.Conn, token secret.Text) (net.Conn, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.Name+Path+c.Cluster.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token.Reveal())
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", protocol)
	request.Header.Set(nodeHeader, c.Node)
	if err := request.Write(conn); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusSwitchingProtocols || response.Header.Get("Upgrade") != protocol {
		why, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		return nil, fmt.Errorf("the service answers %s: %s", response.Status, strings.TrimSpace(string(why)))
	}
	return buffered{conn, reader}, nil
}

// token is signed here, as the API would: it is asked for when that does not answer, too.
func (c *Client) token(now time.Time) (secret.Text, error) {
	data, err := os.ReadFile(c.KeyFile)
	if err != nil {
		return secret.Text{}, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return secret.Text{}, errors.New("the key of the service accounts cannot be read")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return secret.Text{}, errors.New("the key of the service accounts is no RSA key")
	}
	claims, err := json.Marshal(map[string]any{"sub": Account, "aud": Audience, "exp": now.Add(tokenTTL).Unix()})
	if err != nil {
		return secret.Text{}, err
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return secret.Text{}, err
	}
	return secret.New(text + "." + base64.RawURLEncoding.EncodeToString(signature)), nil
}
