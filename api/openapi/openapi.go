// Package openapi is the contract of the HTTP API (ovks-v1.yaml) with the Go types and the server
// interface generated from it.
package openapi

import _ "embed"

// Contract is ovks-v1.yaml.
//
//go:embed ovks-v1.yaml
var Contract []byte
