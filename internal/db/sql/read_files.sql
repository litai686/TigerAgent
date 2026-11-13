-- name: RecordFileRead :exec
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
);

-- name: GetFileRead :one
SELECT * FROM read_files
WHERE session_id = ? AND path_key = ? LIMIT 1;

-- name: ListSessionReadFiles :many
SELECT * FROM read_files
WHERE session_id = ?
ORDER BY read_at DESC;

-- name: DeleteSessionReadFiles :exec
DELETE FROM read_files
WHERE session_id = ?;

-- name: DeleteSessionReadFilesFrom :exec
DELETE FROM read_files
WHERE session_id = ? AND read_at >= ?;
