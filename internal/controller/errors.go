package controller

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
)

// waitError tells what a step waits for. Users read it.
type waitError struct {
	reason string
	// cause is for the log
	cause error
}

func (e *waitError) Error() string {
	if e.cause != nil {
		return e.reason + ": " + e.cause.Error()
	}
	return e.reason
}

func waitFor(format string, args ...any) error {
	return &waitError{reason: fmt.Sprintf(format, args...)}
}

// finalError tells that trying again does not help. Users read it.
type finalError struct{ reason string }

func (e *finalError) Error() string { return e.reason }

// errSkip ends a step that this cluster does not need.
var errSkip = errors.New("not needed")

// isFinal tells whether the same request will be refused again.
func isFinal(err error) bool {
	var final *finalError
	if errors.As(err, &final) {
		return true
	}
	var refusal *clients.Error
	return errors.As(err, &refusal) && !refusal.Foreign &&
		(refusal.Status == http.StatusBadRequest || refusal.Status == http.StatusUnprocessableEntity)
}

// describe is an error for users: without the addresses of the services, which are in the log.
func describe(err error) string {
	var (
		wait  *waitError
		final *finalError
		room  *roomError
	)
	switch {
	case errors.As(err, &wait):
		return wait.reason
	case errors.As(err, &final):
		return final.reason
	case errors.As(err, &room):
		return room.reason
	}
	if text := clients.Describe(err); text != "" {
		return text
	}
	return "an internal error, see the log of the service"
}

func notFoundIsFine(err error) error {
	if clients.IsNotFound(err) {
		return nil
	}
	return err
}
