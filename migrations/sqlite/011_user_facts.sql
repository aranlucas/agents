CREATE TABLE IF NOT EXISTS user_facts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL,
    fact TEXT NOT NULL COLLATE NOCASE,
    saved_by TEXT NOT NULL,
    saved_at INTEGER NOT NULL,
    expires_on TEXT,
    UNIQUE (user_id, fact)
);
