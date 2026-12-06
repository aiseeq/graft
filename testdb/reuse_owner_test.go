package testdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync/atomic"
	"testing"
)

type failedSweepConn struct{ queries *atomic.Int32 }

func (failedSweepConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (failedSweepConn) Close() error                        { return nil }
func (failedSweepConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (failedSweepConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (c failedSweepConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	if c.queries.Add(1) == 1 {
		return nil, io.ErrUnexpectedEOF
	}
	return emptyRows{}, nil
}

type failedSweepConnector struct{ queries atomic.Int32 }

func (c *failedSweepConnector) Connect(context.Context) (driver.Conn, error) {
	return failedSweepConn{queries: &c.queries}, nil
}
func (*failedSweepConnector) Driver() driver.Driver { return nil }

func TestOwnKeepsOwnerKeyAfterFailedSweep(t *testing.T) {
	admin := sql.OpenDB(&failedSweepConnector{})
	defer admin.Close()
	admin.SetMaxIdleConns(0)
	db := &DB{adminDB: admin, prefix: "projectA_test"}
	if err := db.own(t.Context()); err == nil {
		t.Fatal("the first own should fail during the orphan sweep")
	}
	firstConn, firstKey := db.ownerConn, db.owner
	if firstConn == nil {
		t.Fatal("first own did not retain its owner connection")
	}
	if err := db.own(t.Context()); err != nil {
		t.Fatal(err)
	}
	if db.ownerConn != firstConn || db.owner != firstKey {
		t.Errorf("second own changed owner key %x to %x or replaced its connection", firstKey, db.owner)
	}
}
