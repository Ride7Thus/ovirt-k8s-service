// Package secret keeps passwords, tokens and keys out of logs, errors and JSON.
package secret

import (
	"fmt"
	"log/slog"
)

const mask = "***"

// Text is a secret value. However it is printed, logged or encoded, only a mask comes out;
// Reveal gives the value itself.
type Text struct{ value string }

// New makes a secret of a value.
func New(value string) Text { return Text{value: value} }

// Reveal returns the secret itself. Pass it straight to its user, never to a log.
func (t Text) Reveal() string { return t.value }

// IsSet tells whether there is a secret.
func (t Text) IsSet() bool { return t.value != "" }

func (t Text) masked() string {
	if t.value == "" {
		return ""
	}
	return mask
}

// String returns the mask, or "" without a secret.
func (t Text) String() string { return t.masked() }

// Format masks the secret for every verb of fmt, %#v and %x included.
func (t Text) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(t.masked())) }

// MarshalText masks the secret in JSON and other encodings.
func (t Text) MarshalText() ([]byte, error) { return []byte(t.masked()), nil }

// LogValue masks the secret in slog.
func (t Text) LogValue() slog.Value { return slog.StringValue(t.masked()) }
