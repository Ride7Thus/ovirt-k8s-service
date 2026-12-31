// Package auth tells who may use the API: the users with a role of the engine.
//
// The REST API of the engine is asked as the user. It takes the tokens of all SSO clients, so the
// service needs no client of its own, and the session of WebAdmin works too.
package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

var (
	// ErrToken tells that the engine does not know the token, or that it has ended.
	ErrToken = errors.New("the token is not valid")
	// ErrPassword tells that the engine did not let the user in.
	ErrPassword = errors.New("the engine does not accept the user name and the password")
	// ErrRole tells that the user does not have the role.
	ErrRole = errors.New("the user does not have the role for this service")
)

// Users checks the users.
type Users struct {
	engine   *engine.Client
	settings config.Auth
	now      func() time.Time

	mu sync.Mutex
	// known are the ones let in, by the hash of their token. A refusal is not kept: the role may
	// be given any moment.
	known map[[sha256.Size]byte]entry
}

type entry struct {
	name  string
	until time.Time
}

// New makes the check. The client needs no account.
func New(client *engine.Client, settings config.Auth) *Users {
	return &Users{engine: client, settings: settings, now: time.Now, known: map[[sha256.Size]byte]entry{}}
}

// Check returns the name of the user of a token, ErrToken or ErrRole; other errors are the ones of
// the engine.
func (u *Users) Check(ctx context.Context, token secret.Text) (string, error) {
	key := sha256.Sum256([]byte(token.Reveal()))
	u.mu.Lock()
	found, ok := u.known[key]
	u.mu.Unlock()
	if ok && u.now().Before(found.until) {
		return found.name, nil
	}
	name, err := u.ask(ctx, token)
	if err != nil {
		return "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for k, e := range u.known {
		if !now.Before(e.until) {
			delete(u.known, k)
		}
	}
	u.known[key] = entry{name, now.Add(u.settings.CacheTime)}
	return name, nil
}

func (u *Users) ask(ctx context.Context, token secret.Text) (string, error) {
	as := u.engine.As(token)
	user, err := as.Self(ctx)
	if err != nil {
		return "", refusal(err)
	}
	roles := as.SystemRoles
	if u.settings.AnyObject {
		roles = as.AllRoles
	}
	has, err := roles(ctx, user.ID)
	if err != nil {
		return "", refusal(err)
	}
	if !slices.ContainsFunc(has, func(r engine.Role) bool { return r.ID == u.settings.RoleID }) {
		return "", ErrRole
	}
	return user.Name, nil
}

// noLogin is in the 401 for a user the engine knows and who has no role there at all.
const noLogin = "is not authorized to perform login"

// refusal tells what an answer of the engine means for the user. Who is no administrator may not
// even read their own roles.
func refusal(err error) error {
	var answer *clients.Error
	if !errors.As(err, &answer) || answer.Foreign {
		return err
	}
	switch answer.Status {
	case http.StatusUnauthorized:
		if strings.Contains(answer.Message, noLogin) {
			return ErrRole
		}
		return ErrToken
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return ErrRole
	}
	return err
}

// SignIn returns a token for a user with the role, and when it ends if the engine tells. It returns
// ErrPassword or ErrRole otherwise.
func (u *Users) SignIn(ctx context.Context, username string, password secret.Text) (secret.Text, *time.Time, error) {
	token, until, err := u.engine.SignIn(ctx, username, password)
	var answer *clients.Error
	if errors.As(err, &answer) && !answer.Foreign && answer.Status < http.StatusInternalServerError {
		return secret.Text{}, nil, ErrPassword
	}
	if err != nil {
		return secret.Text{}, nil, err
	}
	if _, err := u.Check(ctx, token); err != nil {
		return secret.Text{}, nil, err
	}
	return token, until, nil
}
