package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/auth"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// Users checks the users of the API; *auth.Users does.
type Users interface {
	// Check returns the name of the user of a token
	Check(ctx context.Context, token secret.Text) (string, error)
	// SignIn returns a token and when it ends
	SignIn(ctx context.Context, username string, password secret.Text) (secret.Text, *time.Time, error)
}

func userError(err error) error {
	switch {
	case errors.Is(err, auth.ErrToken):
		return &Error{Status: http.StatusUnauthorized, Detail: "The token is not valid, or it has ended"}
	case errors.Is(err, auth.ErrPassword):
		return &Error{Status: http.StatusUnauthorized, Detail: "The engine does not accept the user name and the password"}
	case errors.Is(err, auth.ErrRole):
		return &Error{Status: http.StatusForbidden, Detail: "The user does not have the role for this service"}
	}
	return err
}

// UserToken is the Authenticator of the users: an SSO token of the engine, in one of two headers.
func UserToken(users Users) Authenticator {
	return func(r *http.Request) (*http.Request, error) {
		token := r.Header.Get("X-Auth-Token")
		if scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Bearer") {
			token = strings.TrimSpace(value)
		}
		if token == "" {
			return nil, &Error{Status: http.StatusUnauthorized, Detail: "An SSO token of the engine is missing"}
		}
		name, err := users.Check(r.Context(), secret.New(token))
		if err != nil {
			return nil, userError(err)
		}
		return r.WithContext(WithUser(r.Context(), name)), nil
	}
}

// CreateToken signs a user in.
func (h handlers) CreateToken(ctx context.Context, request openapi.CreateTokenRequestObject) (openapi.CreateTokenResponseObject, error) {
	if h.Users == nil {
		return nil, &Error{Status: http.StatusBadGateway, Detail: "The service is not connected to the engine"}
	}
	token, until, err := h.Users.SignIn(ctx, request.Body.Username, secret.New(request.Body.Password))
	if err != nil {
		return nil, userError(err)
	}
	return openapi.CreateToken201JSONResponse{Token: token.Reveal(), ExpiresAt: until}, nil
}
