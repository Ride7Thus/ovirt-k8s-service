package clients

import (
	"context"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// Token is the access token of a service, shared by all requests to it. Its lifetime is not
// tracked: the engine also ends a token nobody uses, so only the service knows whether it is
// good.
type Token struct {
	signIn func(ctx context.Context) (secret.Text, error)
	// turn is held by who reads or renews the token; a channel, to give up with the context
	turn    chan struct{}
	current secret.Text
}

// NewToken makes a token that signIn gets when it is needed.
func NewToken(signIn func(ctx context.Context) (secret.Text, error)) *Token {
	return &Token{signIn: signIn, turn: make(chan struct{}, 1)}
}

// Get returns the token, signing in when there is none or when it is still the refused one.
// Requests refused at the same time sign in once.
func (t *Token) Get(ctx context.Context, refused secret.Text) (secret.Text, error) {
	select {
	case t.turn <- struct{}{}:
		defer func() { <-t.turn }()
	case <-ctx.Done():
		return secret.Text{}, ctx.Err()
	}
	if t.current.IsSet() && t.current != refused {
		return t.current, nil
	}
	token, err := t.signIn(ctx)
	if err != nil {
		return secret.Text{}, err
	}
	t.current = token
	return token, nil
}
