-- +goose Up
-- +goose StatementBegin
-- Read tracking used to key rows by the path relative to the server process
-- working directory (filetracker.relpath -> os.Getwd). That directory depends on
-- how the server was launched (the binary directory on Windows, the --cwd
-- workspace after os.Chdir, another instance's directory), so the same file
-- could be stored as "..\..\src\a.go", "src\a.go" or "F:\ws\src\a.go". A lookup
-- computed under a different working directory then missed a row that existed
-- and the edit tool rejected the call with "you must read the file before
-- editing it".
--
-- Lookups now use path_key: the canonical absolute path, folded to lower case
-- on case-insensitive file systems. The change is deliberately additive so that
-- older binaries can keep using the same database (e.g. a separately installed
-- TUI talking to a shared workspace .tigerAgent/tigerAgent.db):
--   * the primary key stays (path, session_id), which is the conflict target the
--     previous RecordFileRead used;
--   * path_key is nullable, so an older writer that omits it still succeeds;
--     such rows are simply invisible to the new keyed lookup and are replaced
--     with a keyed row the next time the file is read.
CREATE TABLE IF NOT EXISTS read_files (
    session_id TEXT NOT NULL CHECK (session_id != ''),
    path TEXT NOT NULL CHECK (path != ''),
    read_at INTEGER NOT NULL,
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE,
    PRIMARY KEY (path, session_id)
);

ALTER TABLE read_files ADD COLUMN path_key TEXT;

-- Backfill only rows that are already absolute: a relative key cannot be
-- resolved after the fact (the working directory that produced it is unknown),
-- so those rows stay key-less and age out on their own.
UPDATE read_files
   SET path_key = lower(path)
 WHERE path_key IS NULL
   AND (path GLOB '[A-Za-z]:*' OR substr(path, 1, 1) = '/');

-- Two spellings of one file (differing only in case) collapse onto the same
-- key; keep the most recent read of each so the unique index below can be
-- created on databases that recorded both.
DELETE FROM read_files
 WHERE path_key IS NOT NULL
   AND rowid NOT IN (
       SELECT rowid FROM (
           SELECT rowid,
                  ROW_NUMBER() OVER (PARTITION BY path_key, session_id ORDER BY read_at DESC) AS rn
             FROM read_files
            WHERE path_key IS NOT NULL
       )
        WHERE rn = 1
   );

CREATE UNIQUE INDEX IF NOT EXISTS idx_read_files_path_key ON read_files (path_key, session_id);
CREATE INDEX IF NOT EXISTS idx_read_files_session_id ON read_files (session_id);
CREATE INDEX IF NOT EXISTS idx_read_files_path ON read_files (path);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_read_files_path_key;
ALTER TABLE read_files DROP COLUMN path_key;
-- +goose StatementEnd
