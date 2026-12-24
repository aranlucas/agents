package config

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func TestLoadNormalizesHTTPAndProviderConfiguration(t *testing.T) {
	env := requiredEnv()
	env["PORT"] = " 9000 "
	env["ALLOWED_ORIGINS"] = " https://app.example.com,https://mobile.example.com, https://app.example.com "
	env["GROQ_API_KEY"] = "secret"

	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTP.Port != "9000" {
		t.Fatalf("port = %q", cfg.HTTP.Port)
	}
	if cfg.Environment != EnvironmentTest {
		t.Fatalf("environment = %q", cfg.Environment)
	}
	if got := strings.Join(cfg.HTTP.Origins, ","); got != "https://app.example.com,https://mobile.example.com" {
		t.Fatalf("origins = %q", got)
	}
	provider, ok := cfg.Providers["groq"]
	if !ok || provider.APIKey != "secret" || provider.BaseURL != "https://api.groq.com/openai/v1" {
		t.Fatalf("provider = %#v, present = %v", provider, ok)
	}
}

func TestProviderAPIsAreSharedByGatewayAndEval(t *testing.T) {
	providers := LoadProviders(func(string) string { return "fixture-key" })
	for name, api := range map[string]ModelAPI{
		"groq": ResponsesAPI, "nvidia": ChatCompletionsAPI,
		"mistral": ChatCompletionsAPI, "zerorouter": ChatCompletionsAPI,
	} {
		if providers[name].API != api {
			t.Errorf("%s API = %q, want %q", name, providers[name].API, api)
		}
	}
}

func TestLoadDefaultsToWildcardOrigin(t *testing.T) {
	env := requiredEnv()
	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.HTTP.Origins, ","); got != "*" {
		t.Fatalf("origins = %q", got)
	}
}

func TestLoadRequiresExplicitEnvironment(t *testing.T) {
	env := requiredEnv()
	delete(env, "APP_ENV")
	_, err := Load(func(key string) string { return env[key] })
	if err == nil || !strings.Contains(err.Error(), "APP_ENV is required") {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestLoadRejectsDevelopmentProfileOnRailway(t *testing.T) {
	env := requiredEnv()
	env["APP_ENV"] = "development"
	env["RAILWAY_ENVIRONMENT_ID"] = "production-environment"
	_, err := Load(func(key string) string { return env[key] })
	if err == nil || !strings.Contains(err.Error(), "APP_ENV must be production") {
		t.Fatalf("Load() error = %v", err)
	}
}

func TestLoadProductionFailsClosed(t *testing.T) {
	base := requiredEnv()
	base["APP_ENV"] = "production"
	base["ALLOWED_ORIGINS"] = "https://agents.example.com"
	base["AUTH_AUDIENCE"] = "https://agents.example.com"

	for name, mutate := range map[string]func(map[string]string){
		"missing origins":       func(env map[string]string) { delete(env, "ALLOWED_ORIGINS") },
		"HTTP origin":           func(env map[string]string) { env["ALLOWED_ORIGINS"] = "http://agents.example.com" },
		"missing auth audience": func(env map[string]string) { delete(env, "AUTH_AUDIENCE") },
		"HTTP auth audience":    func(env map[string]string) { env["AUTH_AUDIENCE"] = "http://agents.example.com" },
		"HTTP auth issuer":      func(env map[string]string) { env["AUTH_ISSUER"] = "http://auth.example.com/api/auth" },
		"bad legacy user IDs":   func(env map[string]string) { env["LEGACY_USER_IDS_BY_SUB"] = "sub-without-user-id" },
	} {
		t.Run(name, func(t *testing.T) {
			env := mapsClone(base)
			mutate(env)
			if _, err := Load(func(key string) string { return env[key] }); err == nil {
				t.Fatal("Load() succeeded")
			}
		})
	}

	cfg, err := Load(func(key string) string { return base[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Environment.IsProduction() || strings.Join(cfg.HTTP.Origins, ",") != "https://agents.example.com" {
		t.Fatalf("production config = %#v", cfg)
	}
	want := Auth{Issuer: "https://auth.aranlucas.workers.dev/api/auth", Audience: "https://agents.example.com"}
	if cfg.Auth.Issuer != want.Issuer || cfg.Auth.Audience != want.Audience || len(cfg.Auth.LegacyUserIDs) != 0 {
		t.Fatalf("production auth = %#v", cfg.Auth)
	}
	if got := cfg.Auth.JWKSURL(); got != "https://auth.aranlucas.workers.dev/api/auth/jwks" {
		t.Fatalf("JWKS URL = %q", got)
	}
}

func TestLoadAuthDefaultsOutsideProduction(t *testing.T) {
	env := requiredEnv()
	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Issuer != "https://auth.aranlucas.workers.dev/api/auth" || cfg.Auth.Audience != "https://agents-gateway-development.up.railway.app" {
		t.Fatalf("development auth = %#v", cfg.Auth)
	}

	env["AUTH_ISSUER"] = "https://auth.example.com/api/auth"
	if _, err := Load(func(key string) string { return env[key] }); err == nil {
		t.Fatal("accepted untrusted issuer")
	}
	delete(env, "AUTH_ISSUER")
	env["AUTH_AUDIENCE"] = "https://agents.example.com"
	cfg, err = Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Issuer != DefaultAuthIssuer || cfg.Auth.Audience != "https://agents.example.com" || cfg.Auth.JWKSURL() != DefaultAuthIssuer+"/jwks" {
		t.Fatalf("auth overrides = %#v", cfg.Auth)
	}
}

func TestLoadLegacyUserIDs(t *testing.T) {
	env := requiredEnv()
	env["LEGACY_USER_IDS_BY_SUB"] = " sub-a = user_2aaa , sub-b=user_2bbb "
	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(cfg.Auth.LegacyUserIDs, map[string]string{"sub-a": "user_2aaa", "sub-b": "user_2bbb"}) {
		t.Fatalf("legacy user IDs = %#v", cfg.Auth.LegacyUserIDs)
	}

	for name, raw := range map[string]string{
		"anonymous thread":          "anon:thread-123=user_2aaa",
		"missing separator":         "sub-a",
		"missing subject":           "=user_2aaa",
		"missing user ID":           "sub-a=",
		"empty entry":               "sub-a=user_2aaa,",
		"not a Clerk user ID":       "sub-a=sub-b",
		"repeated subject":          "sub-a=user_2aaa,sub-a=user_2bbb",
		"two subjects for one user": "sub-a=user_2aaa,sub-b=user_2aaa",
		"oversized subject":         strings.Repeat("s", 257) + "=user_2aaa",
	} {
		t.Run(name, func(t *testing.T) {
			env := requiredEnv()
			env["LEGACY_USER_IDS_BY_SUB"] = raw
			_, err := Load(func(key string) string { return env[key] })
			if err == nil {
				t.Fatal("Load() succeeded")
			}
			// Errors name the variable but never echo account identifiers.
			if !strings.Contains(err.Error(), "LEGACY_USER_IDS_BY_SUB") || strings.Contains(err.Error(), "user_2") {
				t.Fatalf("Load() error = %v", err)
			}
		})
	}
}

func TestLoadProductionAcceptsWildcardOrigin(t *testing.T) {
	env := requiredEnv()
	env["APP_ENV"] = "production"
	env["ALLOWED_ORIGINS"] = "*"
	env["AUTH_AUDIENCE"] = "https://agents.example.com"

	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Environment.IsProduction() || strings.Join(cfg.HTTP.Origins, ",") != "*" {
		t.Fatalf("production wildcard config = %#v", cfg)
	}
}

func TestLoadRejectsInvalidPortAndOriginComponents(t *testing.T) {
	for name, input := range map[string][2]string{
		"invalid port":       {"PORT", "70000"},
		"origin query":       {"ALLOWED_ORIGINS", "https://app.example.com?tenant=one"},
		"origin credentials": {"ALLOWED_ORIGINS", "https://user@app.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			env := requiredEnv()
			env[input[0]] = input[1]
			if _, err := Load(func(key string) string { return env[key] }); err == nil {
				t.Fatal("Load() succeeded")
			}
		})
	}
}

func TestLoadAllowsLocalhostHTTPOriginInProduction(t *testing.T) {
	env := requiredEnv()
	env["APP_ENV"] = "production"
	env["ALLOWED_ORIGINS"] = "http://localhost:3000"
	env["AUTH_AUDIENCE"] = "https://agents.example.com"

	cfg, err := Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Environment.IsProduction() || strings.Join(cfg.HTTP.Origins, ",") != "http://localhost:3000" {
		t.Fatalf("production localhost cors config = %#v", cfg)
	}
}

func TestLoadDatabaseDefaultsToLocalDataFile(t *testing.T) {
	env := map[string]string{"APP_ENV": "production", "RAILWAY_SERVICE_ID": "gateway-service"}
	environment, path, err := LoadDatabase(func(key string) string { return env[key] })
	if err != nil || !environment.IsProduction() || path != ".data/agents.db" {
		t.Fatalf("LoadDatabase() = %q, %q, %v", environment, path, err)
	}
	env["DATABASE_PATH"] = " /data/agents.db "
	if _, path, _ := LoadDatabase(func(key string) string { return env[key] }); path != "/data/agents.db" {
		t.Fatalf("DATABASE_PATH override = %q", path)
	}
}

func TestLoadIntegrationsDefaultsAndValidation(t *testing.T) {
	integrations, err := LoadIntegrations(func(string) string { return "" })
	if err != nil || integrations.KrogerMCPURL != defaultKrogerMCPURL || integrations.TRVLMCPURL != defaultTRVLMCPURL {
		t.Fatalf("defaults = %#v, %v", integrations, err)
	}
	for name, bad := range map[string][2]string{
		"plain HTTP MCP": {"KROGER_MCP_URL", "http://example.com/mcp"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadIntegrations(func(key string) string { return map[string]string{bad[0]: bad[1]}[key] }); err == nil {
				t.Fatal("LoadIntegrations() succeeded")
			}
		})
	}
}

func mapsClone(source map[string]string) map[string]string {
	clone := make(map[string]string, len(source))
	maps.Copy(clone, source)
	return clone
}

func requiredEnv() map[string]string {
	return map[string]string{
		"APP_ENV": "test",
	}
}

// The environment contract is independently specified by the documented
// defaults and overrides; invalid inputs must not change valid pacing policy.
func TestLoadStreamSmoothing(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values map[string]string
		want   StreamSmoothing
	}{
		{name: "defaults", want: StreamSmoothing{Enabled: false, Chunking: "word", CharsPerChunk: 64, ChunkDelay: 18 * time.Millisecond}},
		{name: "overrides", values: map[string]string{"AGUI_STREAM_SMOOTHING": "true", "AGUI_STREAM_CHUNKING": " LINE ", "AGUI_STREAM_CHUNK_SIZE": "32", "AGUI_STREAM_CHUNK_DELAY_MS": "5"}, want: StreamSmoothing{Enabled: true, Chunking: "line", CharsPerChunk: 32, ChunkDelay: 5 * time.Millisecond}},
		{name: "invalid", values: map[string]string{"AGUI_STREAM_SMOOTHING": "bad", "AGUI_STREAM_CHUNKING": "bad", "AGUI_STREAM_CHUNK_SIZE": "0", "AGUI_STREAM_CHUNK_DELAY_MS": "-1"}, want: StreamSmoothing{Enabled: false, Chunking: "word", CharsPerChunk: 64, ChunkDelay: 18 * time.Millisecond}},
		{name: "malformed numbers", values: map[string]string{"AGUI_STREAM_CHUNK_SIZE": "bad", "AGUI_STREAM_CHUNK_DELAY_MS": "bad"}, want: StreamSmoothing{Enabled: false, Chunking: "word", CharsPerChunk: 64, ChunkDelay: 18 * time.Millisecond}},
		{name: "zero delay", values: map[string]string{"AGUI_STREAM_SMOOTHING": "true", "AGUI_STREAM_CHUNK_DELAY_MS": "0", "AGUI_STREAM_CHUNKING": "char"}, want: StreamSmoothing{Enabled: true, Chunking: "char", CharsPerChunk: 64}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			values := requiredEnv()
			maps.Copy(values, tt.values)
			got, err := Load(func(key string) string { return values[key] })
			if err != nil {
				t.Fatal(err)
			}
			if got.Stream != tt.want {
				t.Fatalf("stream = %+v, want %+v", got.Stream, tt.want)
			}
		})
	}
}

// Provider keys go wherever this points, so only development may move them,
// and never in cleartext to another machine.
func TestModelBaseURLIsDevelopmentOnly(t *testing.T) {
	load := func(environment, baseURL string) (Config, error) {
		env := map[string]string{
			"APP_ENV": environment, "MODEL_BASE_URL": baseURL,
			"GROQ_API_KEY": "dummy", "ZEROROUTER_API_KEY": "dummy",
			"ALLOWED_ORIGINS": "https://app.example.com", "AUTH_AUDIENCE": "https://agents.example.com",
		}
		return Load(func(key string) string { return env[key] })
	}
	for _, baseURL := range []string{"http://127.0.0.1:8080/v1", "http://localhost:8080/v1", "https://models.example.com/v1"} {
		cfg, err := load("development", baseURL)
		if err != nil {
			t.Fatalf("development %s: %v", baseURL, err)
		}
		for name, provider := range cfg.Providers {
			if provider.BaseURL != baseURL {
				t.Errorf("%s base URL = %q, want %q", name, provider.BaseURL, baseURL)
			}
		}
		for _, environment := range []string{"test", "production"} {
			if _, err := load(environment, baseURL); err == nil {
				t.Errorf("%s accepted MODEL_BASE_URL %s", environment, baseURL)
			}
		}
	}
	for _, baseURL := range []string{"http://models.example.com/v1", "127.0.0.1:8080", "ftp://localhost/v1", "https://user:pass@models.example.com/v1"} {
		if _, err := load("development", baseURL); err == nil {
			t.Errorf("development accepted MODEL_BASE_URL %s", baseURL)
		}
	}
	for _, environment := range []string{"test", "production"} {
		if _, err := load(environment, ""); err != nil {
			t.Errorf("%s without MODEL_BASE_URL: %v", environment, err)
		}
	}
}
