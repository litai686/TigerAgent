//go:build !((darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)))

package db

import (
	"database/sql"
	"fmt"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

func OpenReadOnly(dbPath string) (*sql.DB, error) {
	roDB, err := driver.Open(fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(1)", dbPath), func(*sqlite3.Conn) error { return nil })
	if err == nil {
		if pingErr := roDB.Ping(); pingErr == nil {
			roDB.SetMaxOpenConns(1)
			return roDB, nil
		}
		roDB.Close()
	}

	rwDB, err := driver.Open(fmt.Sprintf("file:%s?mode=rw&_pragma=busy_timeout(2000)&_pragma=query_only(1)", dbPath), func(*sqlite3.Conn) error { return nil })
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	if err := rwDB.Ping(); err != nil {
		rwDB.Close()
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	rwDB.SetMaxOpenConns(1)
	return rwDB, nil
}
