package clients_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func web(t *testing.T, caFile string) *http.Client {
	t.Helper()
	client, err := clients.NewHTTP(caFile, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestCAFile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(file, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	transport := clients.Transport{Service: "x", HTTP: web(t, file)}
	if err := transport.JSON(t.Context(), http.MethodGet, server.URL, nil, nil); err != nil {
		t.Errorf("with the CA: %v", err)
	}
	transport.HTTP = web(t, "")
	if err := transport.JSON(t.Context(), http.MethodGet, server.URL, nil, nil); err == nil {
		t.Error("an unknown CA was trusted")
	}

	if _, err := clients.NewHTTP(filepath.Join(t.TempDir(), "none"), time.Second); err == nil {
		t.Error("a missing CA file was accepted")
	}
	if err := os.WriteFile(file, []byte("nothing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := clients.NewHTTP(file, time.Second); err == nil {
		t.Error("a CA file without a certificate was accepted")
	}
}

// A web server in front of a service must not make an object look deleted.
func TestForeignAnswers(t *testing.T) {
	tests := map[string]struct {
		status   int
		body     string
		notFound bool
	}{
		"the service":     {http.StatusNotFound, "known", true},
		"no body":         {http.StatusNotFound, "", true},
		"a web server":    {http.StatusNotFound, "<html>Not Found</html>", false},
		"another address": {http.StatusFound, "", false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					t.Errorf("the redirect was followed")
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(server.Close)
			transport := clients.Transport{Service: "x", HTTP: web(t, ""), Message: func(body []byte) string {
				if string(body) == "known" {
					return "known"
				}
				return ""
			}}
			err := transport.JSON(t.Context(), http.MethodGet, server.URL+"/", nil, nil)
			if err == nil || clients.IsNotFound(err) != test.notFound {
				t.Errorf("%v: not found is %t", err, clients.IsNotFound(err))
			}
		})
	}
}

func TestSignInOnce(t *testing.T) {
	var signedIn int
	token := clients.NewToken(func(context.Context) (secret.Text, error) {
		signedIn++
		return secret.New(strings.Repeat("t", signedIn)), nil
	})
	first, err := token.Get(t.Context(), secret.Text{})
	if err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	for range 20 {
		wait.Go(func() {
			if second, err := token.Get(t.Context(), first); err != nil || second == first {
				t.Errorf("%v, the same token: %t", err, second == first)
			}
		})
	}
	wait.Wait()
	if signedIn != 2 {
		t.Errorf("signed in %d times", signedIn)
	}
}

func TestSignInWaitEnds(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	token := clients.NewToken(func(context.Context) (secret.Text, error) {
		close(started)
		<-release
		return secret.New("t"), nil
	})
	done := make(chan struct{})
	go func() { defer close(done); _, _ = token.Get(context.Background(), secret.Text{}) }()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := token.Get(ctx, secret.Text{}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	close(release)
	<-done
}

// The errors of the sign-in are not about the object of the request.
func TestSignInErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusConflict, http.StatusBadGateway, http.StatusForbidden} {
		err := error(&clients.SignInError{Service: "x", Err: &clients.Error{Service: "x", Status: status, Message: "m"}})
		if clients.IsNotFound(err) || clients.IsConflict(err) || clients.OutcomeUnknown(err) || clients.IsForbidden(err) {
			t.Errorf("%d of the sign-in is taken for the one of the request", status)
		}
	}
}

// Requests over the limit wait for their turn, or until nobody waits for them any more.
func TestTurns(t *testing.T) {
	var (
		mu   sync.Mutex
		now  atomic.Int32
		most int32
	)
	free := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		mu.Lock()
		most = max(most, n)
		mu.Unlock()
		<-free
	}))
	defer server.Close()
	transport := &clients.Transport{
		Service: "x", HTTP: server.Client(), Turns: make(chan struct{}, 3), Message: func([]byte) string { return "" },
	}
	var all sync.WaitGroup
	for range 12 {
		all.Go(func() {
			if err := transport.JSON(t.Context(), http.MethodGet, server.URL, nil, nil); err != nil {
				t.Error(err)
			}
		})
	}
	for now.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := transport.JSON(ctx, http.MethodGet, server.URL, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("no turn in time: %v", err)
	}
	close(free)
	all.Wait()
	if n := most; n != 3 {
		t.Errorf("%d at once", n)
	}
}
