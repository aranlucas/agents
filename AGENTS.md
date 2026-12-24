# Repository instructions

- Verify with `make check && make test`. Run checks, tests and builds one at a time and keep the configured worker limits, so the computer stays responsive. No secrets needed. Not covered: real model providers, live auth keys, TRVL, Kroger and Brave, the mobile apps, and the Railway build and plan.
- Review Go agent changes against the [ADK Go reference](https://pkg.go.dev/google.golang.org/adk/v2).
- Validate tool arguments in application handlers; provider schemas do not replace domain validation.
- Keep credentials, user IDs, prompts and session state out of tool-call metadata and logs. Keep each Kroger run and token isolated.
- Migrations in `migrations/sqlite` are filename-ordered and append-only; never edit an applied file.
- List environment keys in `config.Keys`; also declare production-supplied ones in `.railway/railway.go`, because variables omitted there are planned for deletion.
- The HTTP surface is limited to AG-UI, agent runtime, and deployment health endpoints. Do not add frontend code; clients live in their own repositories.
- `cmd/agents` is the only deployable command; keep it first under `cmd/`. Developer tools stay separate.
- After changing models or compaction, `make recall` measures recall. It uses provider credentials and costs money.

## Conventions

- Before adding a script, try an existing tool's flags, declarative config, a maintained plugin, then a one-line Make target. Put assertions in Go tests. A custom script needs Go test coverage and a first comment naming the native option that could not be used and why; quote it in the PR.
- Use maintained libraries for general-purpose code, existing dependencies first. Explain in the PR any new dependency, or why a library did not fit. Use `net/http`, `encoding/json/v2` with `jsontext`, and `go-jose/v4` for access tokens.
- Before adding a test, name the behavior, a credible mistake it catches, and an expected result justified independently of the implementation. Do not reproduce implementation logic in assertions or mocks. Keep only tests that add protection.
- Never delete or weaken a failing test to make the suite pass; record pre-existing failures and investigate new ones as possible product bugs.
