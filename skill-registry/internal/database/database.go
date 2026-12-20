package database

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const (
	DriverSQLite   = "sqlite"
	DriverPostgres = "postgres"
)

// Open creates a database handle for the configured backend.
func Open(driver, dsn string) (*sql.DB, error) {
	if driver == "" {
		driver = DriverSQLite
	}
	switch strings.ToLower(driver) {
	case DriverSQLite, "sqlite3":
		db, err := sql.Open("sqlite3", sqliteDSN(dsn))
		if err != nil {
			return nil, fmt.Errorf("open sqlite database: %w", err)
		}
		if err := configureSQLite(db); err != nil {
			db.Close()
			return nil, err
		}
		return db, nil
	case DriverPostgres, "postgresql":
		db, err := sql.Open("skillforge-postgres", dsn)
		if err != nil {
			return nil, fmt.Errorf("open postgres database: %w", err)
		}
		configurePostgres(db)
		return db, nil
	default:
		return nil, fmt.Errorf("unsupported database driver %q", driver)
	}
}

// sqlitePerConnectionParams are applied by the driver to EVERY pooled connection. busy_timeout and foreign_keys are
// per-connection settings: setting them once with db.Exec configures only whichever pooled connection ran the
// statement, so the other connections failed immediately with "database is locked" under concurrent writes and did
// not enforce foreign keys. _txlock=immediate starts every transaction with BEGIN IMMEDIATE: a deferred
// read-then-write transaction cannot upgrade its read lock once another connection committed (SQLITE_BUSY_SNAPSHOT,
// which busy_timeout does not wait for), so e.g. a version delete failed with "database is locked" while token
// last-used timestamps were written concurrently. An immediate transaction takes the write lock up front and waits.
const sqlitePerConnectionParams = "_busy_timeout=5000&_foreign_keys=on&_synchronous=NORMAL&_txlock=immediate"

// sqliteDSN adds the per-connection parameters unless the DSN already sets its own query parameters.
func sqliteDSN(dsn string) string {
	if strings.Contains(dsn, "?") {
		return dsn
	}
	return dsn + "?" + sqlitePerConnectionParams
}

func configureSQLite(db *sql.DB) error {
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Hour)
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA busy_timeout=5000`,
		`PRAGMA foreign_keys=ON`,
		`PRAGMA synchronous=NORMAL`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			return fmt.Errorf("set sqlite pragma %q: %w", pragma, err)
		}
	}
	return nil
}

func configurePostgres(db *sql.DB) {
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(time.Hour)
	db.SetConnMaxIdleTime(15 * time.Minute)
}
