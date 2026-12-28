package redact

import "testing"

func TestText(t *testing.T) {
	for text, want := range map[string]string{
		"token abcdef.0123456789abcdef, v1.37.4":                                "token ***, v1.37.4",
		"x -----BEGIN EC PRIVATE KEY-----\nabc\n-----END EC PRIVATE KEY----- y": "x *** y",
		"-----BEGIN PRIVATE KEY-----\ncut o":                                    "***",
		"api.0a1b2c3d.ovks.internal:6443, exit status 1":                        "api.0a1b2c3d.ovks.internal:6443, exit status 1",
	} {
		if got := Text(text); got != want {
			t.Errorf("%q", got)
		}
	}
}
