// Command checkmapping checks all SQLite identity columns together, which the Railway config planner cannot do.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/aranlucas/agents/internal/config"
	_ "github.com/glebarez/go-sqlite"
)

func main() {
	apply := flag.String("apply", "", "write validated mapping to a new private env file")
	flag.Parse()
	if flag.NArg() != 1 {
		log.Fatal("usage: checkmapping [--apply output.env] snapshot.sqlite")
	}
	path, err := filepath.Abs(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		log.Fatal(err)
	}
	raw := os.Getenv("LEGACY_USER_IDS_BY_SUB")
	if err = check(db, raw); err != nil {
		log.Fatal(err)
	}
	if *apply == "" {
		log.Print("dry run passed; no files changed")
		return
	}
	f, err := os.OpenFile(*apply, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	if _, err = fmt.Fprintln(f, "LEGACY_USER_IDS_BY_SUB="+raw); err != nil {
		log.Fatal(err)
	}
	if err = f.Close(); err != nil {
		log.Fatal(err)
	}
}

func check(db *sql.DB, raw string) error {
	mapping, err := config.ParseLegacyUserIDs(raw)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(context.Background(), `SELECT m.name,p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p
 WHERE m.type='table' AND p.name IN ('user_id','owner_user_id','clerk_user_id','created_by','scope_user_id')`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var queries []string
	for rows.Next() {
		var table, column string
		if err = rows.Scan(&table, &column); err != nil {
			return err
		}
		queries = append(queries, fmt.Sprintf(`SELECT "%s" FROM "%s"`, column, strings.ReplaceAll(table, `"`, `""`)))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(queries) == 0 {
		return errors.New("no identity columns found")
	}
	ids, err := db.QueryContext(context.Background(), strings.Join(queries, " UNION "))
	if err != nil {
		return err
	}
	defer func() { _ = ids.Close() }()
	seen := map[string]bool{}
	for ids.Next() {
		var id sql.NullString
		if err = ids.Scan(&id); err != nil {
			return err
		}
		seen[id.String] = true
	}
	if err = ids.Err(); err != nil {
		return err
	}
	missing, conflicts, unmapped := 0, 0, 0
	for sub, old := range mapping {
		if seen[sub] {
			conflicts++
		}
		if !seen[old] {
			missing++
		}
		delete(seen, old)
	}
	for id := range seen {
		if strings.HasPrefix(id, "user_") {
			unmapped++
		}
	}
	if missing+conflicts+unmapped > 0 {
		return fmt.Errorf("missing legacy users: %d, subjects with existing data: %d, unmapped legacy users: %d", missing, conflicts, unmapped)
	}
	return nil
}
