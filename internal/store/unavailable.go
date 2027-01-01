package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// IsUnavailable tells whether an error is of a database that does not serve now, and not of a query.
func IsUnavailable(err error) bool {
	var (
		connect *pgconn.ConnectError
		answer  *pgconn.PgError
	)
	if errors.As(err, &connect) {
		return true
	}
	if !errors.As(err, &answer) || len(answer.Code) != 5 {
		return false
	}
	switch answer.Code[:2] {
	case "08", // the connection
		"53", // no memory, no space, too many connections
		"57": // it is stopped, or starts
		return true
	}
	return false
}
