-- 013_fitness_report_revisions.sql
-- A person's current report replaces what the app shows for a source without
-- deleting earlier rows. Side tables instead of ALTER TABLE ADD COLUMN, because
-- every migration runs at each start and SQLite has no ADD COLUMN IF NOT EXISTS.
-- A source or activity with no row here is legacy data: revision 0, shown in full.

-- revision grows by one for every write by a user, across sources, so two
-- writes with the same timestamp still have a strict order. replaces = 1 means
-- only activities stamped with the source's current revision are shown.
CREATE TABLE IF NOT EXISTS fitness_source_state (
    user_id TEXT NOT NULL,
    source TEXT NOT NULL,
    revision INTEGER NOT NULL,
    replaces INTEGER NOT NULL,
    PRIMARY KEY (user_id, source)
);

CREATE TABLE IF NOT EXISTS fitness_activity_revisions (
    user_id TEXT NOT NULL,
    source TEXT NOT NULL,
    source_activity_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    PRIMARY KEY (user_id, source, source_activity_id)
);
