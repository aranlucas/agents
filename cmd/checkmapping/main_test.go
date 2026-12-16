package main

import (
	"context"
	"database/sql"
	"testing"
)

func TestMapping(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(context.Background(), "CREATE TABLE sessions(user_id TEXT); INSERT INTO sessions VALUES ('user_old'), ('taken')"); err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]bool{"new=user_old": true, "taken=user_old": false, "new=user_missing": false, "new=user_old,other=user_old": false, "": false} {
		if err := check(db, raw); (err == nil) != want {
			t.Errorf("check(%q): %v", raw, err)
		}
	}
}
