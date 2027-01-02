// Package fake has stand-ins for the services oVKS calls, for the tests. They keep state like the
// real ones, check every request and answer against the contracts of the neighbours, and fail on
// demand, also after a request was carried out.
package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
)

// Fault is a way to fail. Without After the request is not carried out.
type Fault struct {
	kind   string
	status int
	after  bool
}

// Status answers with an error status.
func Status(status int) Fault { return Fault{kind: "status", status: status} }

// Cut breaks the connection in the middle of the answer.
func Cut() Fault { return Fault{kind: "cut"} }

// Hang does not answer until the client gives up.
func Hang() Fault { return Fault{kind: "hang"} }

// After fails once the request has been carried out.
func (f Fault) After() Fault { f.after = true; return f }

// Call is a request a fake got.
type Call struct {
	// Operation is the operationId in the contract.
	Operation string
	Method    string
	// Status is the one of the answer; 0: there was none.
	Status int
}

// request is a valid one.
type request struct {
	*http.Request
	body []byte
}

// decode reads the JSON body; the defaults of the contract are in it.
func decode[T any](r *request) T {
	var value T
	if err := json.Unmarshal(r.body, &value); err != nil {
		panic(fmt.Sprintf("a valid body does not fit %T: %v", value, err))
	}
	return value
}

// failure is the error of a handler.
type failure struct {
	status  int
	message string
}

// versioned is an answer with an ETag.
type versioned struct {
	etag string
	body any
}

// page is an answer in HTML.
type page string

// handler carries a request out, with the lock of the fake. The answer is a value for JSON, nil
// for none, or a failure.
type handler func(r *request) (status int, answer any)

func fail(status int, format string, args ...any) (int, any) {
	return status, failure{status, fmt.Sprintf(format, args...)}
}

// server is the part all fakes have.
type server struct {
	// URL of the server
	URL string

	t    testing.TB
	name string
	// errorBody makes the body of an error in the format of the service
	errorBody func(operation string, status int, message string) any

	mu     sync.Mutex
	faults map[string][]Fault
	calls  []Call
	quit   chan struct{}
	// older is a service from before the contract: its answers lack properties
	older atomic.Bool
}

// api is a contract and what is behind it.
type api struct {
	prefix   string
	contract []byte
	// zoneless are the properties the service sends without the time zone its contract promises
	zoneless []string
	// signedIn checks the token of a request; it returns 0 when it is good
	signedIn func(operation string, r *http.Request) (status int, message string)
	handlers map[string]handler
	// after runs when an operation has been carried out, without the lock
	after func()
}

// loaded keeps the contracts, by their first byte: reading one takes longer than most tests.
var loaded = struct {
	sync.Mutex
	docs map[*byte]*openapi3.T
}{docs: map[*byte]*openapi3.T{}}

func load(contract []byte, zoneless []string) (*openapi3.T, error) {
	loaded.Lock()
	defer loaded.Unlock()
	if doc := loaded.docs[&contract[0]]; doc != nil {
		return doc, nil
	}
	doc, err := openapi3.NewLoader().LoadFromData(contract)
	if err == nil {
		for _, schema := range doc.Components.Schemas {
			for _, name := range zoneless {
				if p := schema.Value.Properties[name]; p != nil {
					p.Value.Format = ""
				}
			}
		}
		loaded.docs[&contract[0]] = doc
	}
	return doc, err
}

func (s *server) start(t testing.TB, name string, apis ...api) {
	s.t, s.name, s.faults, s.quit = t, name, map[string][]Fault{}, make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.t.Errorf("fake %s: %s %s is not in the contract", s.name, r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	for _, a := range apis {
		doc, err := load(a.contract, a.zoneless)
		if err != nil {
			t.Fatalf("fake %s: the contract: %v", name, err)
		}
		known := map[string]bool{}
		for path, item := range doc.Paths.Map() {
			for method, op := range item.Operations() {
				known[op.OperationID] = true
				route := &routers.Route{Spec: doc, Path: path, PathItem: item, Method: method, Operation: op}
				pattern := method + " " + a.prefix + path
				if strings.HasSuffix(path, "/") {
					pattern += "{$}"
				}
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, a, route) })
			}
		}
		for operation := range a.handlers {
			if !known[operation] {
				t.Fatalf("fake %s: the contract has no operation %s", name, operation)
			}
		}
	}
	web := httptest.NewServer(mux)
	s.URL = web.URL
	t.Cleanup(func() { close(s.quit); web.Close() })
}

// Fail makes the next call of an operation fail; several faults apply to as many calls.
func (s *server) Fail(operation string, faults ...Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[operation] = append(s.faults[operation], faults...)
}

// Calls returns the requests since the start or the last Forget.
func (s *server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Changes returns the operations that were asked to change something, in their order.
func (s *server) Changes() []string {
	var changes []string
	for _, call := range s.Calls() {
		if call.Method != http.MethodGet {
			changes = append(changes, call.Operation)
		}
	}
	return changes
}

// Forget empties the list of calls.
func (s *server) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func (s *server) serve(w http.ResponseWriter, r *http.Request, a api, route *routers.Route) {
	operation := route.Operation.OperationID
	index := s.record(Call{Operation: operation, Method: r.Method})
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	input := s.input(r, route)

	s.mu.Lock()
	var fault Fault
	if queue := s.faults[operation]; len(queue) > 0 {
		fault, s.faults[operation] = queue[0], queue[1:]
	}
	s.mu.Unlock()
	if fault.kind != "" && !fault.after && s.fail(w, r, fault, operation, index) {
		return
	}

	status, answer := s.answer(input, a, operation)
	if a.after != nil {
		a.after()
	}
	if fault.kind != "" && s.fail(w, r, fault, operation, index) {
		return
	}
	s.write(w, input, operation, index, status, answer)
}

func (s *server) record(call Call) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
	return len(s.calls) - 1
}

// answer runs the handler of a request that is valid and signed in.
func (s *server) answer(input *openapi3filter.RequestValidationInput, a api, operation string) (int, any) {
	if status, message := a.signedIn(operation, input.Request); status != 0 {
		return fail(status, "%s", message)
	}
	if err := openapi3filter.ValidateRequest(context.Background(), input); err != nil {
		s.t.Errorf("fake %s: %s: the request is not in the contract: %v", s.name, operation, err)
		return fail(http.StatusUnprocessableEntity, "%v", err)
	}
	handle := a.handlers[operation]
	if handle == nil {
		s.t.Errorf("fake %s: %s is not written", s.name, operation)
		return fail(http.StatusBadGateway, "not written")
	}
	body, err := io.ReadAll(input.Request.Body)
	if err != nil {
		return fail(http.StatusInternalServerError, "%v", err)
	}
	if of := input.Route.Operation.RequestBody; of != nil {
		if media := of.Value.Content["application/json"]; media != nil {
			body = withDefaults(body, media.Schema)
		}
	}
	input.Request.Body = io.NopCloser(bytes.NewReader(body))
	s.mu.Lock()
	defer s.mu.Unlock()
	status, answer := handle(&request{Request: input.Request, body: body})
	if _, failed := answer.(failure); failed || answer == nil {
		return status, answer
	}
	v, tagged := answer.(versioned)
	if tagged {
		answer = v.body
	}
	// as long as nobody changes it
	encoded, err := json.Marshal(answer)
	if err != nil {
		s.t.Errorf("fake %s: %s: %v", s.name, operation, err)
	}
	if tagged {
		return status, versioned{v.etag, json.RawMessage(encoded)}
	}
	return status, json.RawMessage(encoded)
}

// withDefaults adds the defaults of the contract to a body. The validation does it for OpenAPI 3.0
// only.
func withDefaults(body []byte, schema *openapi3.SchemaRef) []byte {
	var value any
	if json.Unmarshal(body, &value) != nil {
		return body
	}
	fill(value, schema.Value)
	filled, err := json.Marshal(value)
	if err != nil {
		return body
	}
	return filled
}

func fill(value any, schema *openapi3.Schema) {
	switch v := value.(type) {
	case map[string]any:
		for name, property := range schema.Properties {
			if _, given := v[name]; !given && property.Value.Default != nil {
				v[name] = property.Value.Default
			}
			if nested := v[name]; nested != nil {
				fill(nested, property.Value)
			}
		}
	case []any:
		if schema.Items != nil {
			for _, item := range v {
				fill(item, schema.Items.Value)
			}
		}
	}
}

// fail answers with a fault, or not at all.
func (s *server) fail(w http.ResponseWriter, r *http.Request, fault Fault, operation string, index int) bool {
	switch fault.kind {
	case "status":
		s.setStatus(index, fault.status)
		s.send(w, fault.status, s.errorBody(operation, fault.status, "made to fail"))
	case "cut":
		// Inside the body: the client of Go repeats a GET that got no answer at all.
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	case "hang":
		select {
		case <-r.Context().Done():
		case <-s.quit:
		}
	}
	return true
}

func (s *server) setStatus(index, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < len(s.calls) {
		s.calls[index].Status = status
	}
}

func (s *server) write(w http.ResponseWriter, input *openapi3filter.RequestValidationInput, operation string, index, status int, answer any) {
	if f, failed := answer.(failure); failed {
		answer = s.errorBody(operation, f.status, f.message)
	}
	if v, tagged := answer.(versioned); tagged {
		w.Header().Set("ETag", v.etag)
		answer = v.body
	}
	s.setStatus(index, status)
	body := s.send(w, status, answer)
	output := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: input, Status: status, Header: w.Header(), Options: input.Options,
	}
	output.SetBodyBytes(body)
	if _, html := answer.(page); html || len(body) == 0 || s.older.Load() {
		// an error of the engine may have none, or a page
		output.Options = &openapi3filter.Options{ExcludeResponseBody: true, IncludeResponseStatus: true}
	}
	if err := openapi3filter.ValidateResponse(context.Background(), output); err != nil {
		s.t.Errorf("fake %s: %s: the answer is not in the contract: %v\n%s", s.name, operation, err, body)
	}
}

func (s *server) send(w http.ResponseWriter, status int, answer any) []byte {
	if answer == nil {
		w.WriteHeader(status)
		return nil
	}
	if html, ok := answer.(page); ok {
		w.Header().Set("Content-Type", "text/html;charset=UTF-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(html)) // #nosec G705 -- only tests read it
		return []byte(html)
	}
	body, err := json.Marshal(answer)
	if err != nil {
		s.t.Errorf("fake %s: %v", s.name, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return body
}

// input prepares the check of a request and its answer.
func (s *server) input(r *http.Request, route *routers.Route) *openapi3filter.RequestValidationInput {
	params := map[string]string{}
	for _, list := range []openapi3.Parameters{route.PathItem.Parameters, route.Operation.Parameters} {
		for _, p := range list {
			if p.Value.In == openapi3.ParameterInPath {
				params[p.Value.Name] = r.PathValue(p.Value.Name)
			}
		}
	}
	return &openapi3filter.RequestValidationInput{
		Request: r, PathParams: params, Route: route,
		Options: &openapi3filter.Options{
			MultiError:            true,
			IncludeResponseStatus: true,
			AuthenticationFunc:    openapi3filter.NoopAuthenticationFunc,
		},
	}
}
