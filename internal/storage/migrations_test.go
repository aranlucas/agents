package storage

import "testing"

// A migration that fails part way must leave neither its earlier statements
// nor its schema_migrations marker behind.
func TestRunMigrationRollsBackEarlierStatementsAndMarkerOnFailure(t *testing.T) {
	db := newTestDB(t)
	const failing = `CREATE TABLE migration_probe (id INTEGER PRIMARY KEY);
INSERT INTO migration_probe VALUES (1);
INSERT INTO migration_missing VALUES (1);`
	if err := db.runMigration(t.Context(), "999_failing_probe", failing); err == nil {
		t.Fatal("failing migration succeeded")
	}
	var tables, markers int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sqlite_schema WHERE name = 'migration_probe'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM schema_migrations WHERE version = '999_failing_probe'").Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if tables != 0 || markers != 0 {
		t.Fatalf("failed migration left %d tables and %d markers", tables, markers)
	}
}

// Trigger bodies contain semicolons, and every start replays each migration.
func TestRunMigrationKeepsTriggerBodiesWholeAndRepeats(t *testing.T) {
	db := newTestDB(t)
	const withTrigger = `CREATE TABLE IF NOT EXISTS trigger_probe (id INTEGER PRIMARY KEY, copied INTEGER);
CREATE TRIGGER IF NOT EXISTS trigger_probe_copy AFTER INSERT ON trigger_probe
BEGIN
    UPDATE trigger_probe SET copied = NEW.id WHERE id = NEW.id;
END;
INSERT OR IGNORE INTO trigger_probe (id) VALUES (7);`
	for range 2 {
		if err := db.runMigration(t.Context(), "998_trigger_probe", withTrigger); err != nil {
			t.Fatal(err)
		}
	}
	var copied int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT copied FROM trigger_probe WHERE id = 7").Scan(&copied); err != nil || copied != 7 {
		t.Fatalf("trigger body did not run: copied=%d err=%v", copied, err)
	}
}
