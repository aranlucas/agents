// Package config defines the immutable process configuration boundary. It is
// the only package that reads the environment; every variable the service
// understands is listed in Keys.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGatewayPort  = "8000"
	defaultDatabasePath = ".data/agents.db"
	defaultKrogerMCPURL = "https://ai-meal-planner-mcp.aranlucas.workers.dev/mcp"
	defaultTRVLMCPURL   = "https://trvl-production.up.railway.app/mcp"
	// DefaultAuthIssuer is the shared auth (sidequest-labs/auth).
	DefaultAuthIssuer = "https://auth.aranlucas.workers.dev/api/auth"
	// developmentAuthAudience is the development gateway's resource
	// identifier in the shared auth. Production names its own.
	developmentAuthAudience = "https://agents-gateway-development.up.railway.app"
	// legacyUserIDPrefix starts every Clerk user ID. Requiring it keeps a
	// legacy mapping from pointing at another shared-auth user's rows.
	legacyUserIDPrefix = "user_"
	maximumIdentifier  = 256
)

// Key describes one environment variable the service reads.
type Key struct {
	Name string
	// Railway marks variables that must be declared in .railway/railway.go
	// because production reads a value that Railway, not a default, supplies.
	Railway bool
}

// Keys is the complete inventory of environment variables read by config.
// A test keeps .railway/railway.go consistent with it.
var Keys = []Key{
	{Name: "APP_ENV", Railway: true},
	{Name: "PORT"},
	{Name: "DATABASE_PATH"},
	{Name: "ALLOWED_ORIGINS", Railway: true},
	{Name: "AUTH_ISSUER"},
	{Name: "AUTH_AUDIENCE", Railway: true},
	{Name: "LEGACY_USER_IDS_BY_SUB", Railway: true},
	{Name: "GROQ_API_KEY", Railway: true},
	{Name: "MISTRAL_API_KEY", Railway: true},
	{Name: "NVIDIA_NIM_API_KEY", Railway: true},
	{Name: "ZEROROUTER_API_KEY", Railway: true},
	{Name: "MODEL_BASE_URL"},
	{Name: "BRAVE_API_KEY", Railway: true},
	{Name: "KROGER_MCP_URL"},
	{Name: "TRVL_MCP_URL"},
	{Name: "TRVL_MCP_CLIENT_SECRET", Railway: true},
	{Name: "SENTRY_DSN", Railway: true},
	{Name: "AGUI_STREAM_SMOOTHING"},
	{Name: "AGUI_STREAM_CHUNKING"},
	{Name: "AGUI_STREAM_CHUNK_SIZE"},
	{Name: "AGUI_STREAM_CHUNK_DELAY_MS"},
	{Name: "STARTUP_TRACE"},
	// Provided by Railway at runtime.
	{Name: "RAILWAY_GIT_COMMIT_SHA"},
	{Name: "RAILWAY_ENVIRONMENT_ID"},
	{Name: "RAILWAY_ENVIRONMENT_NAME"},
	{Name: "RAILWAY_PROJECT_ID"},
	{Name: "RAILWAY_SERVICE_ID"},
}

// Provider describes one OpenAI-compatible inference endpoint.
type Provider struct {
	Name              string
	BaseURL           string
	API               ModelAPI
	APIKey            string
	Model             string
	ReasoningEffort   string
	RequestsPerMinute int
	Fallbacks         []string
	// FirstContentTimeout bounds the wait for text or a tool call, not reasoning.
	// Zero preserves the normal request deadline.
	FirstContentTimeout time.Duration
}

// ModelAPI selects the provider's OpenAI-compatible HTTP surface.
type ModelAPI string

const (
	ResponsesAPI       ModelAPI = "responses"
	ChatCompletionsAPI ModelAPI = "chat_completions"
)

// HTTP contains listener and browser-origin policy.
type HTTP struct {
	Port    string
	Origins []string
}

// Integrations holds third-party endpoints and credentials used by agents.
type Integrations struct {
	BraveAPIKey  string
	KrogerMCPURL string
	TRVLMCPURL   string
	// TRVLMCPClientSecret signs the travel agent in to TRVL through the shared
	// auth. Without it the travel agent runs without TRVL tools.
	TRVLMCPClientSecret string
}

// Auth configures verification of the shared auth's access tokens.
type Auth struct {
	// Issuer is the shared auth's issuer, the exact iss of its tokens.
	Issuer string
	// Audience is this gateway's resource identifier in the shared auth.
	// Clients request tokens for it, and it must appear in their aud.
	Audience string
	// LegacyUserIDs maps shared-auth subjects (sub) to the Clerk user IDs
	// that keyed their rows before the move to the shared auth.
	LegacyUserIDs map[string]string
}

// JWKSURL is where the shared auth publishes its signing keys.
func (a Auth) JWKSURL() string { return a.Issuer + "/jwks" }

// Environment identifies the runtime safety profile. It is intentionally
// explicit: silently treating an unlabelled Railway deployment as local
// development would re-enable wildcard-origin defaults.
type Environment string

const (
	EnvironmentDevelopment Environment = "development"
	EnvironmentTest        Environment = "test"
	EnvironmentProduction  Environment = "production"
)

// IsProduction reports whether deployed, fail-closed validation applies.
func (e Environment) IsProduction() bool { return e == EnvironmentProduction }

// Config is fully validated before a process opens a listener.
type Config struct {
	Environment  Environment
	DatabasePath string
	Auth         Auth
	Stream       StreamSmoothing
	HTTP         HTTP
	Providers    map[string]Provider
	Integrations Integrations
	SentryDSN    string
	// Version is the deployed commit, used as the telemetry release.
	Version      string
	StartupTrace bool
}

type providerEnv struct {
	name, key, baseURL string
	api                ModelAPI
}

var providerEnvs = []providerEnv{
	{name: "groq", key: "GROQ_API_KEY", baseURL: "https://api.groq.com/openai/v1", api: ResponsesAPI},
	{name: "nvidia", key: "NVIDIA_NIM_API_KEY", baseURL: "https://integrate.api.nvidia.com/v1", api: ChatCompletionsAPI},
	{name: "mistral", key: "MISTRAL_API_KEY", baseURL: "https://api.mistral.ai/v1", api: ChatCompletionsAPI},
	{name: "zerorouter", key: "ZEROROUTER_API_KEY", baseURL: "https://zerorouter.fly.dev/v1", api: ChatCompletionsAPI},
}

// Load reads and validates the gateway's configuration. Production requires
// every credential the full agent surface is built with, so a missing value
// fails the deploy instead of the first request that needs it.
func Load(getenv func(string) string) (Config, error) {
	cfg, err := loadCommon(getenv, defaultGatewayPort)
	if err != nil {
		return Config{}, err
	}
	if cfg.HTTP.Origins, err = loadOrigins(env(getenv, "ALLOWED_ORIGINS"), cfg.Environment); err != nil {
		return Config{}, err
	}
	if cfg.Auth, err = loadAuth(getenv, cfg.Environment); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadDatabase validates the minimal configuration needed by the migration
// command.
func LoadDatabase(getenv func(string) string) (Environment, string, error) {
	if getenv == nil {
		return "", "", errors.New("environment reader is required")
	}
	environment, err := loadEnvironment(getenv)
	if err != nil {
		return "", "", err
	}
	return environment, envDefault(getenv, "DATABASE_PATH", defaultDatabasePath), nil
}

func loadCommon(getenv func(string) string, defaultPort string) (Config, error) {
	environment, databasePath, err := LoadDatabase(getenv)
	if err != nil {
		return Config{}, err
	}
	port, err := loadPort(getenv, defaultPort)
	if err != nil {
		return Config{}, err
	}
	integrations, err := loadIntegrations(getenv)
	if err != nil {
		return Config{}, err
	}
	providers := LoadProviders(getenv)
	if err := overrideModelBaseURL(providers, env(getenv, "MODEL_BASE_URL"), environment); err != nil {
		return Config{}, err
	}
	startupTrace, _ := strconv.ParseBool(env(getenv, "STARTUP_TRACE"))
	return Config{
		Environment:  environment,
		DatabasePath: databasePath,
		HTTP:         HTTP{Port: port},
		Stream:       loadStreamSmoothing(getenv),
		Providers:    providers,
		Integrations: integrations,
		SentryDSN:    env(getenv, "SENTRY_DSN"),
		Version:      env(getenv, "RAILWAY_GIT_COMMIT_SHA"),
		StartupTrace: startupTrace,
	}, nil
}

// LoadIntegrations reads agent endpoints and credentials without requiring
// persistence, so local evaluation shares production defaults.
func LoadIntegrations(getenv func(string) string) (Integrations, error) {
	if getenv == nil {
		return Integrations{}, errors.New("environment reader is required")
	}
	return loadIntegrations(getenv)
}

func loadIntegrations(getenv func(string) string) (Integrations, error) {
	result := Integrations{
		BraveAPIKey:         env(getenv, "BRAVE_API_KEY"),
		KrogerMCPURL:        envDefault(getenv, "KROGER_MCP_URL", defaultKrogerMCPURL),
		TRVLMCPURL:          envDefault(getenv, "TRVL_MCP_URL", defaultTRVLMCPURL),
		TRVLMCPClientSecret: env(getenv, "TRVL_MCP_CLIENT_SECRET"),
	}
	for name, raw := range map[string]string{"KROGER_MCP_URL": result.KrogerMCPURL, "TRVL_MCP_URL": result.TRVLMCPURL} {
		if err := validateHTTPSURL(name, raw); err != nil {
			return Integrations{}, err
		}
	}
	return result, nil
}

func loadPort(getenv func(string) string, fallback string) (string, error) {
	port := envDefault(getenv, "PORT", fallback)
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return "", errors.New("PORT must be an integer between 1 and 65535")
	}
	return port, nil
}

// LoadProviders reads the shared OpenAI-compatible endpoint inventory without
// loading runtime persistence. This keeps local eval independent from the
// database while using the same provider names, keys, and base URLs as
// production.
func LoadProviders(getenv func(string) string) map[string]Provider {
	providers := make(map[string]Provider)
	if getenv == nil {
		return providers
	}
	for _, item := range providerEnvs {
		if key := env(getenv, item.key); key != "" {
			providers[item.name] = Provider{Name: item.name, BaseURL: item.baseURL, API: item.api, APIKey: key}
		}
	}
	return providers
}

// overrideModelBaseURL points every configured provider at one server, such as
// a local fake. Provider API keys are sent there, so only development may set
// it, and plain HTTP must stay on this machine.
func overrideModelBaseURL(providers map[string]Provider, raw string, environment Environment) error {
	if raw == "" {
		return nil
	}
	if environment != EnvironmentDevelopment {
		return errors.New("MODEL_BASE_URL is only allowed when APP_ENV is development")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "https" && !isLocalHTTPOrigin(parsed)) {
		return errors.New("MODEL_BASE_URL must be an absolute HTTPS URL, or HTTP on localhost")
	}
	for name, provider := range providers {
		provider.BaseURL = raw
		providers[name] = provider
	}
	return nil
}

func env(getenv func(string) string, key string) string {
	return strings.TrimSpace(getenv(key))
}

func envDefault(getenv func(string) string, key, fallback string) string {
	if value := env(getenv, key); value != "" {
		return value
	}
	return fallback
}

func loadEnvironment(getenv func(string) string) (Environment, error) {
	raw := strings.ToLower(env(getenv, "APP_ENV"))
	if raw == "" {
		if onRailway(getenv) {
			return "", errors.New("APP_ENV is required on Railway and must be production")
		}
		return "", errors.New("APP_ENV is required (development, test, or production)")
	}
	environment := Environment(raw)
	switch environment {
	case EnvironmentDevelopment, EnvironmentTest, EnvironmentProduction:
	default:
		return "", fmt.Errorf("invalid APP_ENV %q (want development, test, or production)", raw)
	}
	if onRailway(getenv) && !environment.IsProduction() {
		return "", errors.New("APP_ENV must be production on Railway")
	}
	return environment, nil
}

func onRailway(getenv func(string) string) bool {
	for _, key := range []string{"RAILWAY_ENVIRONMENT_ID", "RAILWAY_ENVIRONMENT_NAME", "RAILWAY_PROJECT_ID", "RAILWAY_SERVICE_ID"} {
		if env(getenv, key) != "" {
			return true
		}
	}
	return false
}

// loadAuth fails closed: production must name the gateway's audience, since a
// default would accept tokens minted for another deployment.
func loadAuth(getenv func(string) string, environment Environment) (Auth, error) {
	result := Auth{
		Issuer:   envDefault(getenv, "AUTH_ISSUER", DefaultAuthIssuer),
		Audience: env(getenv, "AUTH_AUDIENCE"),
	}
	if result.Audience == "" {
		if environment.IsProduction() {
			return Auth{}, errors.New("AUTH_AUDIENCE is required in production: set it to this gateway's resource identifier in the shared auth")
		}
		result.Audience = developmentAuthAudience
	}
	if result.Issuer != DefaultAuthIssuer {
		return Auth{}, errors.New("AUTH_ISSUER must match the shared auth exactly")
	}
	if err := validateHTTPSURL("AUTH_AUDIENCE", result.Audience); err != nil {
		return Auth{}, err
	}
	legacy, err := ParseLegacyUserIDs(env(getenv, "LEGACY_USER_IDS_BY_SUB"))
	if err != nil {
		return Auth{}, err
	}
	result.LegacyUserIDs = legacy
	return result, nil
}

// ParseLegacyUserIDs parses comma-separated <sub>=<Clerk user ID> pairs. Errors
// name the entry by position and never echo account identifiers.
func ParseLegacyUserIDs(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	bySubject := make(map[string]string)
	owners := make(map[string]bool)
	for index, entry := range strings.Split(raw, ",") {
		subject, userID, found := strings.Cut(entry, "=")
		subject, userID = strings.TrimSpace(subject), strings.TrimSpace(userID)
		switch {
		case !found || subject == "anonymous" || strings.HasPrefix(subject, "anon:") || strings.HasPrefix(subject, legacyUserIDPrefix) || strings.ContainsAny(userID, "=\r\n") || strings.ContainsAny(subject, "\r\n") || subject == "" || userID == "" || len(subject) > maximumIdentifier || len(userID) > maximumIdentifier:
			return nil, fmt.Errorf("LEGACY_USER_IDS_BY_SUB entry %d must be <sub>=<Clerk user ID>", index+1)
		case !strings.HasPrefix(userID, legacyUserIDPrefix):
			return nil, fmt.Errorf("LEGACY_USER_IDS_BY_SUB entry %d must map to a Clerk user ID (%s...)", index+1, legacyUserIDPrefix)
		case bySubject[subject] != "":
			return nil, fmt.Errorf("LEGACY_USER_IDS_BY_SUB entry %d repeats a subject", index+1)
		case owners[userID]:
			return nil, fmt.Errorf("LEGACY_USER_IDS_BY_SUB entry %d maps a second subject to the same Clerk user ID", index+1)
		}
		bySubject[subject] = userID
		owners[userID] = true
	}
	return bySubject, nil
}

func validateHTTPSURL(name, raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("%s must be an absolute HTTPS URL", name)
	}
	return nil
}

func loadOrigins(raw string, environment Environment) ([]string, error) {
	if raw == "" {
		if environment.IsProduction() {
			return nil, errors.New("ALLOWED_ORIGINS is required in production")
		}
		return []string{"*"}, nil
	}
	var origins []string
	for value := range strings.SplitSeq(raw, ",") {
		origin := strings.TrimSpace(value)
		if origin == "*" {
			return []string{"*"}, nil
		}
		parsed, err := url.Parse(origin)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return nil, fmt.Errorf("invalid allowed origin %q", origin)
		}
		if environment.IsProduction() && parsed.Scheme == "http" && !isLocalHTTPOrigin(parsed) {
			return nil, fmt.Errorf("production allowed origin %q must use HTTPS", origin)
		}
		if !slices.Contains(origins, origin) {
			origins = append(origins, origin)
		}
	}
	return origins, nil
}

func isLocalHTTPOrigin(parsed *url.URL) bool {
	host := parsed.Hostname()
	return parsed.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}
