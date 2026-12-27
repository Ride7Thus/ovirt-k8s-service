package config

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// option is a value of a configuration file; section and key are in lower case.
type option struct{ section, key, value string }

// parseINI reads [SECTION] headers and "key = value" (or "key: value") lines. Lines that
// start with # or ; are comments; a value is taken as it is, without quotes or expansion.
func parseINI(r io.Reader) ([]option, error) {
	var options []option
	section := ""
	scanner := bufio.NewScanner(r)
	for number := 1; scanner.Scan(); number++ {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[':
			if line[len(line)-1] != ']' {
				return nil, fmt.Errorf("line %d: a section header without ]", number)
			}
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
		default:
			// the line is not shown: it may hold a password
			at := strings.IndexAny(line, "=:")
			if at < 1 {
				return nil, fmt.Errorf("line %d: not a 'key = value' line", number)
			}
			if section == "" {
				return nil, fmt.Errorf("line %d: an option before the first [SECTION]", number)
			}
			options = append(options, option{
				section: section,
				key:     strings.ToLower(strings.TrimSpace(line[:at])),
				value:   strings.TrimSpace(line[at+1:]),
			})
		}
	}
	return options, scanner.Err()
}
