package gateway

import (
	"testing"

	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/aranlucas/agents/internal/config"
	"github.com/aranlucas/agents/internal/storage"
)

// loadComposeConfig loads the development configuration the production
// composition tests share: dummy provider keys, one local model server, the
// given database file and the test audience. It also returns the signing keys
// of issuer. An empty legacyUserIDs leaves LEGACY_USER_IDS_BY_SUB unset.
func loadComposeConfig(t *testing.T, issuer *authtest.Server, modelURL, databasePath, legacyUserIDs string) (config.Config, *auth.KeySet) {
	t.Helper()
	keys, err := auth.NewKeySet(issuer.JWKSURL(), issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_ENV": "development", "MODEL_BASE_URL": modelURL + "/v1",
		"GROQ_API_KEY": "dummy-groq", "ZEROROUTER_API_KEY": "dummy-zerorouter",
		"DATABASE_PATH": databasePath, "AUTH_AUDIENCE": authtest.Audience, "LEGACY_USER_IDS_BY_SUB": legacyUserIDs,
	}
	cfg, err := config.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg, keys
}

// openMigratedDB opens and migrates a SQLite file and returns it with its
// ADK session service. The database closes when the test ends.
func openMigratedDB(t *testing.T, path string) (*storage.DB, *storage.SessionService) {
	t.Helper()
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	sessions, err := db.NewSessionService()
	if err != nil {
		t.Fatal(err)
	}
	return db, sessions
}
