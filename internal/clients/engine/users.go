package engine

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// User is a user the engine knows.
type User struct {
	ID string `json:"id"`
	// Name is <login>@<authorization provider>, "admin@internal-authz" for one
	Name string `json:"user_name"`
}

// Role of the engine.
type Role struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// As makes the client of whoever has a token. It is for the user of one request: a token the engine
// refuses stays refused.
func (c *Client) As(token secret.Text) *Client {
	given := false
	as := &Client{base: c.base, sso: c.sso}
	as.token = clients.NewToken(func(context.Context) (secret.Text, error) {
		if given {
			return secret.Text{}, &clients.Error{Service: Name, Status: http.StatusUnauthorized, Message: "the token is not valid"}
		}
		given = true
		return token, nil
	})
	as.api = clients.Transport{
		Service: Name, HTTP: c.sso.HTTP, Message: message, Token: as.token, Refused: http.StatusUnauthorized, Authorize: Authorize,
	}
	return as
}

// Self returns the user of the client. The engine tells it for the tokens of all its SSO clients, the
// ones of WebAdmin too.
func (c *Client) Self(ctx context.Context) (User, error) {
	var api struct {
		User struct {
			ID string `json:"id"`
		} `json:"authenticated_user"`
	}
	if err := c.get(ctx, "", &api); err != nil {
		return User{}, err
	}
	if api.User.ID == "" {
		return User{}, &clients.UnansweredError{Service: Name, Err: errors.New("the answer does not tell the user")}
	}
	var user User
	err := c.get(ctx, "/users/"+url.PathEscape(api.User.ID), &user)
	return user, err
}

// SystemRoles returns the roles a user has on the whole system.
func (c *Client) SystemRoles(ctx context.Context, user string) ([]Role, error) {
	var answer struct {
		Roles []Role `json:"role"`
	}
	err := c.get(ctx, "/users/"+url.PathEscape(user)+"/roles", &answer)
	return answer.Roles, err
}

// AllRoles returns the roles a user has on any object, also through a group.
func (c *Client) AllRoles(ctx context.Context, user string) ([]Role, error) {
	var answer struct {
		Permissions []struct {
			Role Role `json:"role"`
		} `json:"permission"`
	}
	err := c.get(ctx, "/users/"+url.PathEscape(user)+"/permissions", &answer)
	roles := make([]Role, len(answer.Permissions))
	for i, p := range answer.Permissions {
		roles[i] = p.Role
	}
	return roles, err
}

// Roles returns the roles there are.
func (c *Client) Roles(ctx context.Context) ([]Role, error) {
	var answer struct {
		Roles []Role `json:"role"`
	}
	err := c.get(ctx, "/roles", &answer)
	return answer.Roles, err
}

// Users returns the users the engine knows.
func (c *Client) Users(ctx context.Context) ([]User, error) {
	var answer struct {
		Users []User `json:"user"`
	}
	err := c.get(ctx, "/users", &answer)
	return answer.Users, err
}

// AddUser makes a user of an authorization provider known to the engine.
func (c *Client) AddUser(ctx context.Context, name, provider string) (User, error) {
	var user User
	err := c.api.JSON(ctx, http.MethodPost, c.base+"/api/users",
		map[string]any{"user_name": name, "domain": map[string]string{"name": provider}}, &user)
	return user, err
}

// GrantSystemRole gives a user a role on the whole system.
func (c *Client) GrantSystemRole(ctx context.Context, user, role string) error {
	type ref struct {
		ID string `json:"id"`
	}
	return c.api.JSON(ctx, http.MethodPost, c.base+"/api/permissions", map[string]ref{"user": {user}, "role": {role}}, nil)
}
