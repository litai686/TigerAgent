package db

import (
	"context"
)

const getFileRead = `-- name: GetFileRead :one
SELECT session_id, path, read_at, path_key FROM read_files
WHERE session_id = ? AND path_key = ? LIMIT 1
`

type GetFileReadParams struct {
	SessionID string `json:"session_id"`
	PathKey   string `json:"path_key"`
}

func (q *Queries) GetFileRead(ctx context.Context, arg GetFileReadParams) (ReadFile, error) {
	row := q.queryRow(ctx, q.getFileReadStmt, getFileRead, arg.SessionID, arg.PathKey)
	var i ReadFile
	err := row.Scan(&i.SessionID, &i.Path, &i.ReadAt, &i.PathKey)
	return i, err
}

const listSessionReadFiles = `-- name: ListSessionReadFiles :many
SELECT session_id, path, read_at, path_key FROM read_files
WHERE session_id = ?
ORDER BY read_at DESC
`

func (q *Queries) ListSessionReadFiles(ctx context.Context, sessionID string) ([]ReadFile, error) {
	rows, err := q.query(ctx, q.listSessionReadFilesStmt, listSessionReadFiles, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ReadFile{}
	for rows.Next() {
		var i ReadFile
		if err := rows.Scan(&i.SessionID, &i.Path, &i.ReadAt, &i.PathKey); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const recordFileRead = `-- name: RecordFileRead :exec
INSERT OR REPLACE INTO read_files (
    session_id,
    path,
    path_key,
    read_at
) VALUES (
    ?,
    ?,
    ?,
    strftime('%s', 'now')
)
`

type RecordFileReadParams struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	PathKey   string `json:"path_key"`
}

func (q *Queries) RecordFileRead(ctx context.Context, arg RecordFileReadParams) error {
	_, err := q.exec(ctx, q.recordFileReadStmt, recordFileRead, arg.SessionID, arg.Path, arg.PathKey)
	return err
}

const deleteSessionReadFiles = `-- name: DeleteSessionReadFiles :exec
DELETE FROM read_files
WHERE session_id = ?
`

func (q *Queries) DeleteSessionReadFiles(ctx context.Context, sessionID string) error {
	_, err := q.exec(ctx, q.deleteSessionReadFilesStmt, deleteSessionReadFiles, sessionID)
	return err
}

const deleteSessionReadFilesFrom = `-- name: DeleteSessionReadFilesFrom :exec
DELETE FROM read_files
WHERE session_id = ? AND read_at >= ?
`

type DeleteSessionReadFilesFromParams struct {
	SessionID string `json:"session_id"`
	ReadAt    int64  `json:"read_at"`
}

func (q *Queries) DeleteSessionReadFilesFrom(ctx context.Context, arg DeleteSessionReadFilesFromParams) error {
	_, err := q.exec(ctx, q.deleteSessionReadFilesFromStmt, deleteSessionReadFilesFrom, arg.SessionID, arg.ReadAt)
	return err
}
