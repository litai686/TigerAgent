-- name: GetMessage :one
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages
WHERE id = ? LIMIT 1;

-- name: ListMessagesBySession :many
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages
WHERE session_id = ?
ORDER BY created_at ASC, rowid ASC;

-- name: ListMessagesBySessionLast :many
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages
WHERE session_id = ?
ORDER BY created_at DESC, rowid DESC
LIMIT ?;

-- name: ListMessagesBySessionBefore :many
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages m
WHERE m.session_id = ? AND m.rowid < (SELECT c.rowid FROM messages c WHERE c.id = ?)
ORDER BY m.created_at DESC, m.rowid DESC
LIMIT ?;

-- name: CreateMessage :one
INSERT INTO messages (
    id,
    session_id,
    role,
    parts,
    model,
    provider,
    is_summary_message,
    created_at,
    updated_at
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, strftime('%s', 'now'), strftime('%s', 'now')
)
RETURNING id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
;

-- name: UpdateMessage :exec
UPDATE messages
SET
    parts = ?,
    finished_at = ?,
    updated_at = strftime('%s', 'now')
WHERE id = ?;


-- name: DeleteMessage :exec
DELETE FROM messages
WHERE id = ?;

-- name: DeleteSessionMessages :exec
DELETE FROM messages
WHERE session_id = ?;

-- name: ListUserMessagesBySession :many
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages
WHERE session_id = ? AND role = 'user'
ORDER BY created_at DESC, rowid DESC;

-- name: ListAllUserMessages :many
SELECT id, session_id, role, parts, model, created_at, updated_at, finished_at, provider, is_summary_message, is_compressed
FROM messages
WHERE role = 'user'
ORDER BY created_at DESC, rowid DESC;

-- name: MarkMessageCompressed :exec
UPDATE messages
SET is_compressed = ?, updated_at = strftime('%s', 'now')
WHERE id = ?;
