package grocerystore

import (
	"context"
	json "encoding/json/v2"
	"testing"

	"github.com/aranlucas/agents/internal/storage"
)

// scriptedRunner supplies database rows for decoding and failure-path tests.
type scriptedRunner func([]storage.Statement) []storage.Result

func (respond scriptedRunner) Run(_ context.Context, statements ...storage.Statement) ([]storage.Result, error) {
	return respond(statements), nil
}

func newFixtureStore(t *testing.T, respond func([]storage.Statement) []storage.Result) *Store {
	t.Helper()
	return NewStore(scriptedRunner(respond))
}

func mutationResult(changes int64) storage.Result {
	result := storage.Result{Success: true}
	result.Meta.Changes = changes
	return result
}

func queryResult(t *testing.T, rows ...any) storage.Result {
	t.Helper()
	result := storage.Result{Success: true}
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		result.Rows = append(result.Rows, encoded)
	}
	return result
}
