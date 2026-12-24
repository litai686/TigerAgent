//go:build (darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64))

package db

import (
	"database/sql"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite"
)

func OpenReadOnly(dbPath string) (*sql.DB, error) {
	roParams := url.Values{}
	roParams.Set("mode", "ro")
	roParams.Add("_pragma", "busy_timeout(2000)")
	roParams.Add("_pragma", "query_only(1)")
	roDSN := fmt.Sprintf("file:%s?%s", dbPath, roParams.Encode())
	if conn, err := sql.Open("sqlite", roDSN); err == nil {
		if pingErr := conn.Ping(); pingErr == nil {
			conn.SetMaxOpenConns(1)
			return conn, nil
		}
		conn.Close()
	}

	rwParams := url.Values{}
	rwParams.Set("mode", "rw")
	rwParams.Add("_pragma", "busy_timeout(2000)")
	rwParams.Add("_pragma", "query_only(1)")
	rwDSN := fmt.Sprintf("file:%s?%s", dbPath, rwParams.Encode())
	conn, err := sql.Open("sqlite", rwDSN)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	conn.SetMaxOpenConns(1)
	return conn, nil
}
