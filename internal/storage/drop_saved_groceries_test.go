package storage

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/database"
)

// savedGroceryRows fills the tables 012 drops; survivingRows fills every other
// table an earlier migration made.
const savedGroceryRows = `
INSERT INTO households VALUES ('hh', 'Home', 'user_a', 1);
INSERT INTO household_members VALUES ('hh', 'user_a', 'owner', 1), ('hh', 'user_b', 'member', 1);
INSERT INTO household_invites VALUES ('ABCDEFGH', 'hh', 'user_a', 9, 5, 1);
INSERT INTO grocery_lists VALUES ('list', 'hh', 'user_a', 'Weekly', 'active', 1, 1), ('mine', NULL, 'user_a', 'Mine', 'archived', 1, 1);
INSERT INTO grocery_list_items VALUES ('item', 'list', 'Milk', '2', NULL, 0, 'user_a', NULL, NULL, 1);
INSERT INTO grocery_list_item_upcs VALUES ('item', '0001');
INSERT INTO grocery_list_item_product_refs VALUES ('item', 'kroger', '0001');
INSERT INTO recipes VALUES ('recipe', 'hh', 'user_a', 'Pasta', '', '', '', 'active', 1, 1);
INSERT INTO recipe_ingredients VALUES ('ing', 'recipe', 'Pasta', '1', 'lb', '', 0);
INSERT INTO recipe_steps VALUES ('step', 'recipe', 'Boil', 0);
INSERT INTO recipe_tags VALUES ('recipe', 'dinner', 0);
INSERT INTO grocery_resource_artifacts VALUES ('list', 'list', 'user_a', 'grocery-list.json', 1, 1);
`

const survivingRows = `
INSERT INTO provider_limits VALUES ('brave', 1, 2, 3);
INSERT INTO pending_client_tools VALUES ('grocery_agent', 'user_a', 't', 'c', 'show', '{}', NULL, 'pending', 1, 2);
INSERT INTO telegram_link_tokens VALUES ('hash', 1, 2, 3, NULL, 4);
INSERT INTO telegram_account_links VALUES (1, 'user_a', 2, 3, NULL);
INSERT INTO fitness_activities (user_id, source, source_activity_id, name, start_date, updated_at) VALUES ('user_a', 'health', '1', 'Run', '2026-01-01', 1);
INSERT INTO fitness_sync_sources VALUES ('user_a', 'health', '2026-01-01', 1);
INSERT INTO pantry_items VALUES ('user_a', 'Eggs', 'eggs', 12, 1, NULL);
INSERT INTO equipment_items VALUES ('user_a', 'Wok', 'wok', NULL, 1);
INSERT INTO shopping_orders VALUES ('order', 'user_a', 1, 3.5, 1, NULL, NULL);
INSERT INTO shopping_order_items VALUES ('order', 0, '0002', 'Bread', 1, 3.5);
INSERT INTO shopping_order_item_product_refs VALUES ('order', 0, 'kroger', '0002');
INSERT INTO preferred_stores VALUES ('user_a', 'loc', 'Kroger', '', '', 1);
INSERT INTO preferred_store_providers VALUES ('user_a', 'kroger');
INSERT INTO kroger_account_links VALUES ('sub', 'user_a', 1);
INSERT INTO shopping_profile_artifacts VALUES ('user_a', 'user_a', 'shopping-profile.json', 1, 1, 'digest', 1);
INSERT INTO shopping_profile_artifact_versions VALUES ('user_a', 1, 1);
INSERT INTO shopping_profile_artifact_cleanup_jobs VALUES ('user_a', 1, 1);
INSERT INTO agui_active_runs VALUES ('grocery_agent', 'user_a', 't', 'r', 'active', 0, 1, 1, 9);
INSERT INTO agui_active_run_events VALUES ('grocery_agent', 'user_a', 't', 'r', 0, '{}', 1);
INSERT INTO artifacts VALUES ('grocery_library', 'user_a', 'user_a', 'grocery-list.json', 1, '{}', 'application/json', 'digest', 1), ('travel_agent', 'user_a', 't', 'trip.json', 1, '{}', 'application/json', 'digest', 1);
INSERT INTO user_facts (user_id, fact, saved_by, saved_at) VALUES ('user_a', 'No nuts', 'grocery_agent', 1);
`

// TestDroppingSavedGroceriesKeepsEverythingElse migrates a database that holds
// a row in every table of the previous schema, then restarts: every start replays
// the migrations that created the dropped tables.
func TestDroppingSavedGroceriesKeepsEverythingElse(t *testing.T) {
	const drop = "012_drop_saved_groceries"
	dropped := []string{
		"grocery_list_item_product_refs", "grocery_list_item_upcs", "grocery_list_items", "grocery_lists",
		"grocery_resource_artifacts", "household_invites", "household_members", "households",
		"recipe_ingredients", "recipe_steps", "recipe_tags", "recipes",
	}
	db, err := Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	migrate := func(include func(version string) bool) {
		for _, item := range migrations {
			if !include(item.version) {
				continue
			}
			if err := db.runMigration(t.Context(), item.version, item.source); err != nil {
				t.Fatal(err)
			}
		}
	}
	migrate(func(version string) bool { return version < drop })
	sessions, err := db.adkSessionService()
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(sessions); err != nil {
		t.Fatal(err)
	}
	created, err := sessions.Create(t.Context(), &session.CreateRequest{
		AppName: "grocery_agent", UserID: "user_a", SessionID: "t",
		State: map[string]any{"shopping_list": []string{"milk"}, "user:diet": "vegan", "app:notice": "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	event := session.NewEvent(t.Context(), "run")
	event.Author = "grocery_agent"
	if err := sessions.AppendEvent(t.Context(), created.Session, event); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().ExecContext(t.Context(), savedGroceryRows+survivingRows); err != nil {
		t.Fatal(err)
	}

	want := databaseContents(t, db)
	for table, rows := range want {
		if len(rows) < 2 {
			t.Fatalf("%s has no sample row", table)
		}
	}
	for _, table := range dropped {
		if want[table] == nil {
			t.Fatalf("%s did not exist before the drop", table)
		}
		delete(want, table)
	}
	for _, start := range []string{"first start", "restart"} {
		migrate(func(version string) bool { return version <= drop })
		got := databaseContents(t, db)
		got["schema_migrations"] = slices.DeleteFunc(got["schema_migrations"], func(row string) bool {
			return strings.Contains(row, drop)
		})
		for table := range got {
			if want[table] == nil {
				t.Errorf("%s: %s exists", start, table)
			}
		}
		for table, rows := range want {
			if !slices.Equal(got[table], rows) {
				t.Errorf("%s changed %s:\n got %v\nwant %v", start, table, got[table], rows)
			}
		}
	}
}

// databaseContents maps each table to its schema (with indexes and triggers)
// followed by its rows.
func databaseContents(t *testing.T, db *DB) map[string][]string {
	t.Helper()
	query := func(sql string) []map[string]any {
		results, err := db.Run(t.Context(), Statement{SQL: sql})
		if err != nil {
			t.Fatal(err)
		}
		var rows []map[string]any
		if err := decodeRows(results, 0, &rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	contents := map[string][]string{}
	for _, row := range query("SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'") {
		table := row["name"].(string)
		lines := []string{fmt.Sprint(query(fmt.Sprintf("SELECT type, name, sql FROM sqlite_schema WHERE tbl_name = '%s' ORDER BY type, name", table)))}
		for _, stored := range query(fmt.Sprintf("SELECT * FROM %q ORDER BY 1, 2", table)) {
			lines = append(lines, fmt.Sprint(stored))
		}
		contents[table] = lines
	}
	return contents
}
