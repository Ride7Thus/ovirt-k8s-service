// Package redact takes secrets out of the output of kubeadm.
package redact

import "regexp"

var secrets = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)|\b[a-z0-9]{6}\.[a-z0-9]{16}\b`)

// Text replaces private keys and bootstrap tokens.
func Text(text string) string { return secrets.ReplaceAllString(text, "***") }
