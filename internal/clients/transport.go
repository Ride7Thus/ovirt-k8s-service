package clients

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Timeout is for one request, its answer included. autoscaling asks the engine itself before
	// it answers some of them.
	Timeout = 30 * time.Second
	// maxAnswer is far above the longest list a service sends.
	maxAnswer = 32 << 20
	// maxMessage is how much of an error text is kept.
	maxMessage = 1000
)

// NewHTTP makes the HTTP client for the services. caFile has more certificate authorities to
// trust than the system does, normally the one of the engine; "" for none.
func NewHTTP(caFile string, timeout time.Duration) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// the services are in the network of the engine: a proxy of the environment is not for them
	transport.Proxy = nil
	if caFile != "" {
		pem, err := os.ReadFile(caFile) // #nosec G304 -- named in the configuration
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s has no certificate", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		// followed, a POST would become a GET, and the token could go to another host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// Transport sends the requests of one service.
type Transport struct {
	// Service is the name in the errors.
	Service string
	HTTP    *http.Client
	// Token signs the requests in; nil: they carry what they need.
	Token *Token
	// Authorize puts the token into a request.
	Authorize func(r *http.Request, token secret.Text)
	// Refused are the statuses for a token that is not good any more.
	Refused []int
	// Message finds the text in the body of an error; "" when it has none.
	Message func(body []byte) string
	// Turns has room for as many requests as may be on their way at once, the others wait; nil: no limit.
	Turns chan struct{}
}

// Do sends a request. When the token is refused, the service has not carried the request out: it
// is sent once more with a new token. Nothing else is repeated. An answer that is no success is an
// *Error, a missing or broken one an *UnansweredError. The body of the answer is in memory
// already.
func (t *Transport) Do(r *http.Request) (*http.Response, error) {
	if t.Token == nil {
		return t.send(r)
	}
	token, err := t.Token.Get(r.Context(), secret.Text{})
	if err != nil {
		return nil, &SignInError{Service: t.Service, Err: err}
	}
	t.Authorize(r, token)
	response, err := t.send(r)
	if !slices.ContainsFunc(t.Refused, func(status int) bool { return hasStatus(err, status) }) {
		return response, err
	}
	refusal := err
	if token, err = t.Token.Get(r.Context(), token); err != nil {
		return nil, &SignInError{Service: t.Service, Err: err}
	}
	again := r.Clone(r.Context())
	if r.Body != nil && r.Body != http.NoBody {
		if r.GetBody == nil {
			return nil, refusal
		}
		if again.Body, err = r.GetBody(); err != nil {
			return nil, err
		}
	}
	t.Authorize(again, token)
	return t.send(again)
}

func (t *Transport) send(r *http.Request) (*http.Response, error) {
	if t.Turns != nil {
		select {
		case t.Turns <- struct{}{}:
			defer func() { <-t.Turns }()
		case <-r.Context().Done():
			return nil, &UnansweredError{Service: t.Service, Err: errors.Join(errNoTurn, r.Context().Err())}
		}
	}
	start, status := time.Now(), 0
	defer func() { metrics.Request(t.Service, status, time.Since(start)) }()
	response, err := t.HTTP.Do(r) // #nosec G704 -- the addresses are the ones of the configuration
	if err != nil {
		// without the URL around it: the operation is known to who asked
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return nil, &UnansweredError{Service: t.Service, Err: err}
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer+1))
	if err != nil {
		return nil, &UnansweredError{Service: t.Service, Err: err}
	}
	status = response.StatusCode
	if len(body) > maxAnswer {
		return nil, &UnansweredError{Service: t.Service, Err: errors.New("the answer is too long")}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		message := t.Message(body)
		if len(message) > maxMessage {
			message = strings.ToValidUTF8(message[:maxMessage], "") + "..."
		}
		return nil, &Error{
			Service: t.Service, Status: response.StatusCode, Message: message,
			Foreign: message == "" && len(bytes.TrimSpace(body)) > 0,
		}
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

// JSON sends a request with a JSON body (nil: none) and reads the JSON answer into out (nil: it is
// not looked at).
func (t *Transport) JSON(ctx context.Context, method, address string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	r, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return err
	}
	r.Header.Set("Accept", "application/json")
	if in != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	response, err := t.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if out == nil {
		return nil
	}
	return t.Decode(response, out)
}

// Decode reads a JSON answer. One that cannot be read is as good as none.
func (t *Transport) Decode(response *http.Response, out any) error {
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return &UnansweredError{Service: t.Service, Err: fmt.Errorf("the answer is not the JSON expected: %w", err)}
	}
	return nil
}
