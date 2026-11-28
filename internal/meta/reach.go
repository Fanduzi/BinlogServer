package meta

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

// PingMeta checks that the metadata store answers; ctx bounds it.
func (s *MySQLTaskStore) PingMeta(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("no metadata store")
	}
	return s.db.PingContext(ctx)
}

// MetaUnreachable reports whether err means the store did not answer.
func (s *MySQLTaskStore) MetaUnreachable(err error) bool { return IsUnreachable(err) }

// IsUnreachable: err is a timeout or a connection-level failure, not an SQL
// error the server returned. A read-only server (1290) or a missing grant
// answered, so it is reachable; those have their own finding kinds.
func IsUnreachable(err error) bool {
	if err == nil {
		return false
	}
	var me *mysqlDriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 2002, 2003, 2006, 2013:
			return true
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, mysqlDriver.ErrInvalidConn) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}
