package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// Every pooled SQLite connection, not only the first one, must wait for locks and enforce foreign keys.
func TestSQLitePragmasApplyToEveryPooledConnection(t *testing.T) {
	db, err := Open(DriverSQLite, filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	var conns []*sql.Conn
	for i := 0; i < 5; i++ {
		c, err := db.Conn(ctx) // distinct connections: none is returned to the pool before the loop ends
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var timeout, fk int
		if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if timeout != 5000 || fk != 1 {
			t.Errorf("connection %d: busy_timeout=%d foreign_keys=%d, want 5000 and 1", i, timeout, fk)
		}
		c.Close()
	}
}

// A read-then-write transaction must not fail with "database is locked" while another connection keeps committing
// (the registry writes token last-used timestamps concurrently with every authenticated request).
func TestSQLiteReadThenWriteTransactionsSurviveConcurrentWriters(t *testing.T) {
	db, err := Open(DriverSQLite, filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO t (id, n) VALUES (1, 0), (2, 0)`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	stop := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				writerDone <- nil
				return
			default:
			}
			if _, err := db.ExecContext(ctx, `UPDATE t SET n = n + 1 WHERE id = 2`); err != nil {
				writerDone <- err
				return
			}
		}
	}()
	for i := 0; i < 200; i++ {
		err := func() error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT n FROM t WHERE id = 1`).Scan(&n); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE t SET n = ? WHERE id = 1`, n+1); err != nil {
				return err
			}
			return tx.Commit()
		}()
		if err != nil {
			close(stop)
			<-writerDone
			t.Fatalf("transaction %d: %v", i, err)
		}
	}
	close(stop)
	if err := <-writerDone; err != nil {
		t.Fatalf("concurrent writer: %v", err)
	}
}
