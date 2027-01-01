// Package clients has what the clients of the neighbouring services share: how they sign in, what
// they do when the token is refused, and how a failure is told.
package clients

import (
	"errors"
	"fmt"
	"net"
	"net/http"
)

// Error is a refusal: the service answered, and not with a success.
type Error struct {
	// Service is the name of the service, as in GET /v1/info.
	Service string
	// Status is the HTTP status.
	Status int
	// Message is the text of the service.
	Message string
	// Foreign tells that the body is not in the format of the service: something in front of it
	// answered, or the address is wrong.
	Foreign bool
}

func (e *Error) Error() string {
	if e.Foreign && e.Status >= http.StatusBadGateway && e.Status <= http.StatusGatewayTimeout {
		// the web server before it, while the service is stopped
		return fmt.Sprintf("%s does not answer: %d %s", e.Service, e.Status, http.StatusText(e.Status))
	}
	if e.Foreign {
		return fmt.Sprintf("%s: %d %s, not in the format of the service: is its address right?",
			e.Service, e.Status, http.StatusText(e.Status))
	}
	if e.Message == "" {
		return fmt.Sprintf("%s answered %d %s", e.Service, e.Status, http.StatusText(e.Status))
	}
	return fmt.Sprintf("%s answered %d: %s", e.Service, e.Status, e.Message)
}

// UnansweredError tells that there was no complete answer: the service is not reachable, did not
// answer in time, or the connection broke.
type UnansweredError struct {
	Service string
	Err     error
}

func (e *UnansweredError) Error() string {
	return fmt.Sprintf("%s did not answer: %v", e.Service, e.Err)
}

func (e *UnansweredError) Unwrap() error { return e.Err }

// SignInError tells that the service gave no token, so the request was not sent.
type SignInError struct {
	Service string
	Err     error
}

func (e *SignInError) Error() string { return fmt.Sprintf("sign in to %s: %v", e.Service, e.Err) }

func (e *SignInError) Unwrap() error { return e.Err }

// IsNotFound tells whether the service said that there is no such object. The 404 of a web server
// in front of it does not count: the object would be taken for deleted.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict tells whether the state of the object, or another one with its name, forbids the
// request.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

// IsForbidden tells whether the service did not accept the token of the request.
func IsForbidden(err error) bool {
	return hasStatus(err, http.StatusUnauthorized) || hasStatus(err, http.StatusForbidden)
}

// IsRefused tells whether the service will never carry out this request as it is. Not so when it did
// not accept the token or is busy.
func IsRefused(err error) bool {
	refusal, ok := answered(err)
	if !ok || refusal.Foreign || refusal.Status < http.StatusBadRequest || refusal.Status >= http.StatusInternalServerError {
		return false
	}
	switch refusal.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return true
}

// errNoTurn tells that a request has not left this service.
var errNoTurn = errors.New("too many requests are on their way")

// NotCarriedOut tells whether the service has surely not got the request, or not looked at it. Without an
// answer it may still carry it out later.
func NotCarriedOut(err error) bool {
	var (
		signIn *SignInError
		dial   *net.OpError
		answer *Error
	)
	switch {
	case errors.As(err, &signIn), errors.Is(err, errNoTurn):
		return true
	case errors.As(err, &dial):
		return dial.Op == "dial"
	case errors.As(err, &answer):
		// 503 is also of the web server in front, when the service does not run
		return answer.Status == http.StatusUnauthorized || answer.Status == http.StatusServiceUnavailable
	}
	return false
}

func hasStatus(err error, status int) bool {
	refusal, ok := answered(err)
	return ok && !refusal.Foreign && refusal.Status == status
}

// answered finds the refusal of the request itself, not the one of the sign-in before it.
func answered(err error) (*Error, bool) {
	var signIn *SignInError
	var refusal *Error
	if errors.As(err, &signIn) || !errors.As(err, &refusal) {
		return nil, false
	}
	return refusal, true
}

// OutcomeUnknown tells whether the service may have carried out the request that failed. The
// clients never repeat such a request. Whoever sent it has to look whether the object exists
// before sending it again.
func OutcomeUnknown(err error) bool {
	var signIn *SignInError
	if errors.As(err, &signIn) {
		return false
	}
	var unanswered *UnansweredError
	if errors.As(err, &unanswered) {
		return true
	}
	refusal, ok := answered(err)
	return ok && refusal.Status >= http.StatusInternalServerError
}

// Describe tells users why a request failed, without the addresses of the services. It returns ""
// for an error that is not one of this package.
func Describe(err error) string {
	var (
		signIn     *SignInError
		refusal    *Error
		unanswered *UnansweredError
	)
	switch {
	case errors.As(err, &signIn):
		return "cannot sign in to " + signIn.Service
	case errors.As(err, &refusal):
		return refusal.Error()
	case errors.As(err, &unanswered):
		return unanswered.Service + " does not answer"
	}
	return ""
}
