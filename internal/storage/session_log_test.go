package storage

import (
	"io"
	"os"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"
)

func TestFailedSessionStatementLogsNoUserData(t *testing.T) {
	db := newTestDB(t)
	sessions, err := db.adkSessionService()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Run(t.Context(), Statement{SQL: "ALTER TABLE sessions RENAME TO gone"}); err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	_, err = sessions.Create(t.Context(), &session.CreateRequest{AppName: "travel", UserID: "user-123", SessionID: "t1", State: map[string]any{"note": "allergic to kiwi"}})
	_, _ = sessions.List(t.Context(), &session.ListRequest{AppName: "travel", UserID: "user-123"})
	os.Stderr = old
	_ = w.Close()
	out, readErr := io.ReadAll(r)
	if readErr != nil || err == nil || !strings.Contains(string(out), "INSERT INTO") {
		t.Fatalf("log = %q, errors = %v / %v", out, err, readErr)
	}
	if strings.Contains(string(out), "user-123") || strings.Contains(string(out), "kiwi") {
		t.Fatalf("log = %q", out)
	}
}
