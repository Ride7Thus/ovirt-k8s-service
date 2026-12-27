// Package version holds the build information set by the linker (see the Makefile).
package version

import "fmt"

// Set with -ldflags -X.
var (
	Version   = "0.0.0"
	Commit    = "unknown"
	BuildDate = ""
)

// String describes the build of the named command in one line.
func String(command string) string {
	s := fmt.Sprintf("%s %s (commit %s", command, Version, Commit)
	if BuildDate != "" {
		s += ", built " + BuildDate
	}
	return s + ")"
}
