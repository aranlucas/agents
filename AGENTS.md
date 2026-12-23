# Repository instructions

- Use `make`; verify with `make check && make test`. Run validation commands sequentially; do not overlap checks, tests, or builds. Keep the configured worker limits so local validation leaves the computer responsive.
- That command is what CI's Go job runs, plus `make build` there. It needs no secrets or network once modules are downloaded, and takes about 1–2 minutes with a warm build cache. `internal/gateway/conversation_test.go` runs a full conversation with a tool call against a local fake provider. Not covered: real model providers, the shared auth's live signing keys, the TRVL, Kroger and Brave services, the mobile apps, and the Railway build and plan.
- Keep one root Go module, command entry points in `cmd`, and service implementation in `internal`. `cmd/agents` is the deployable command; developer tools stay separate.
- Review Go agent changes against the [ADK Go reference](https://pkg.go.dev/google.golang.org/adk/v2).
- Validate tool arguments in application handlers; provider schemas do not replace domain validation.
- Use one SQLite file for persistence. ADK sessions use ADK's `session/database` service; application tables use `internal/storage`. Migrations in `migrations/sqlite` are filename-ordered and append-only; never edit an applied file.
- Define environment configuration in `internal/config` and list keys in `config.Keys`; production-supplied variables must also be declared in `.railway/railway.go`.
- The HTTP surface is limited to AG-UI, agent runtime, and deployment health endpoints.
- This repository is the Go service only. Clients (the mobile apps) live in their own repositories; do not add frontend code here.

## Tooling

Before adding scripts or package scripts, try existing tool flags/subcommands, declarative config, maintained plugins, then a one-line Make target. Put assertions in Go tests. Custom scripts must cover repository-specific behavior unavailable through those options; their first comment names the native option that could not be used and why, they have Go test coverage, and the adding PR quotes that comment.

Use maintained libraries for general-purpose code, preferring existing dependencies. Dependency additions explain the choice in the PR; custom alternatives explain why the library did not fit.

- HTTP routing and clients: `net/http`.
- JSON: `encoding/json/v2` and `encoding/json/jsontext`.
- Shared-auth access-token verification: `github.com/go-jose/go-jose/v4` (`internal/auth`).

## Tests

- Before adding a test, identify the observable behavior, a credible mistake it should catch, and an expected result justified independently of the implementation.
- Prefer small, fast, reliable tests whose failures identify the broken behavior. Use integration or E2E tests for interactions that isolated tests cannot establish.
- Do not reproduce implementation logic in assertions or mocks. Protect contracts rather than incidental internal structure.
- Distinguish temporary development scaffolding from checks worth maintaining. Retain tests only when they add meaningful protection beyond the retained suite.
- Never delete or weaken a failing test merely to make the suite pass; record pre-existing failures and investigate new failures as possible product bugs.
