package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

const (
	firstPause = 2 * time.Second
	maxPause   = time.Minute
	// requestTimeout is for one request; the service asks its neighbours meanwhile
	requestTimeout = 90 * time.Second
	// maxAnswer is far above a configuration with all its certificates
	maxAnswer = 1 << 20
	// downloadTimeout is for a snapshot of up to 8 GiB
	downloadTimeout = 20 * time.Minute
)

// refusal is an answer that asking again does not change.
type refusal struct {
	status int
	detail string
}

func (e *refusal) Error() string {
	return fmt.Sprintf("the service answered %d: %s", e.status, e.detail)
}

// server is ovks-server.
type server struct {
	base  string
	token string
	http  *http.Client
	// sleep waits; false when the context is over
	sleep func(context.Context, time.Duration) bool
	log   func(message string, err error)
}

// authorities reads the ones to trust, and no others.
func authorities(caFile string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caFile) // #nosec G304 -- /etc/pki/ovirt-k8s-service/ca.pem
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s has no certificate", caFile)
	}
	return pool, nil
}

// newHTTP makes a client that trusts the authorities in a file only, not the ones of the system. It
// connects to address, if there is one, whatever the host in the URL is.
func newHTTP(caFile, address string) (*http.Client, error) {
	pool, err := authorities(caFile)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{
		Timeout: requestTimeout,
		// no proxy either
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, named string) (net.Conn, error) {
				if address != "" {
					named = address
				}
				return dialer.DialContext(ctx, network, named)
			},
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
		},
		// the token goes to the service only
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func checkServer(address string) (string, error) {
	base, err := url.Parse(address)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", errors.New("the address of the service has to be https://<host>/<path>")
	}
	return strings.TrimSuffix(address, "/"), nil
}

// post asks until there is an answer: 200, 204 or a *refusal. The service may be down for long, and
// 202 is "not your turn yet".
func (s *server) post(ctx context.Context, path string, body, answer any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	pause := firstPause
	for {
		wait, err := s.once(ctx, path, data, answer)
		var final *refusal
		if err == nil && wait == 0 || errors.As(err, &final) {
			return err
		}
		if err != nil {
			s.log("the service cannot be used now, asking again", err)
			// not all nodes at once when it is back
			wait = max(wait, pause/2+rand.N(pause/2)) // #nosec G404 -- no secret
			pause = min(2*pause, maxPause)
		} else {
			pause = firstPause
		}
		if !s.sleep(ctx, wait) {
			return errors.Join(context.Cause(ctx), err)
		}
	}
}

// once sends a request. A pause without an error is the one the service asks for.
func (s *server) once(ctx context.Context, path string, data []byte, answer any) (time.Duration, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Auth-Token", s.token)
	response, err := s.http.Do(r) // #nosec G704 -- the address cloud-init has written
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
	if err != nil {
		return 0, err
	}
	if len(body) > maxAnswer {
		return 0, errors.New("the answer is too long")
	}
	switch response.StatusCode {
	case http.StatusOK:
		if json.Unmarshal(body, answer) != nil {
			return 0, errors.New("the answer is not the JSON it should be") // its text may be a key
		}
		return 0, nil
	case http.StatusNoContent:
		return 0, nil
	case http.StatusAccepted:
		return retryAfter(response), nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity:
		return 0, &refusal{response.StatusCode, detailOf(body)}
	case http.StatusTooManyRequests:
		return retryAfter(response), errors.New("too many requests")
	}
	return 0, fmt.Errorf("the service answered %d: %s", response.StatusCode, detailOf(body))
}

// download asks until it has the file: of this size and with this checksum.
func (s *server) download(ctx context.Context, path string, body any, to string, size int64, sum string) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for pause := firstPause; ; pause = min(2*pause, maxPause) {
		wait, err := s.fetch(ctx, path, data, to, size, sum)
		var final *refusal
		if err == nil || errors.As(err, &final) {
			return err
		}
		s.log("the snapshot cannot be had now, asking again", err)
		if !s.sleep(ctx, max(wait, pause)) {
			return errors.Join(context.Cause(ctx), err)
		}
	}
}

func (s *server) fetch(ctx context.Context, path string, data []byte, to string, size int64, sum string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Auth-Token", s.token)
	// the context has the time for it
	web := *s.http
	web.Timeout = 0
	response, err := web.Do(r) // #nosec G704 -- the address cloud-init has written
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
		text, _ := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
		return 0, &refusal{response.StatusCode, detailOf(text)}
	case http.StatusTooManyRequests:
		return retryAfter(response), errors.New("too many requests")
	default:
		return 0, fmt.Errorf("the service answered %d", response.StatusCode)
	}
	file, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- on the disk of the cluster
	if err != nil {
		return 0, err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, size+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return 0, err
	}
	if n != size || hex.EncodeToString(hash.Sum(nil)) != sum {
		return 0, fmt.Errorf("%d bytes have come of %d, or others", n, size)
	}
	return 0, nil
}

func retryAfter(response *http.Response) time.Duration {
	seconds, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil {
		seconds = 10
	}
	return min(max(time.Duration(seconds)*time.Second, time.Second), 5*time.Minute)
}

func detailOf(body []byte) string {
	var answer openapi.Error
	if json.Unmarshal(body, &answer) != nil || answer.Detail == "" {
		return "no reason given"
	}
	return answer.Detail
}
