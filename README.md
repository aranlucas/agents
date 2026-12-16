# Agents

Go gateway that hosts AI agents over AG-UI (CopilotKit's runtime protocol), built on Google's ADK with one SQLite database. Its clients are the mobile apps [agents-mobile](https://github.com/aranlucas/agents-mobile) and [grocery-agent-mobile](https://github.com/aranlucas/grocery-agent-mobile).

## Run locally

You need Go (version from [mise.toml](mise.toml), minimum in [go.mod](go.mod)), Make, and [Portless](https://github.com/vercel-labs/portless) (`npm install -g portless`).

~~~sh
cp .env.example .env
make dev
~~~

Startup needs `APP_ENV`, `GROQ_API_KEY`, and `OPENROUTER_API_KEY`. In development, Clerk defaults to the repository's test tenant; production also requires `CLERK_JWKS_URL`, `CLERK_ISSUER`, and `ALLOWED_ORIGINS`. `CLERK_SECRET_KEY` enables Kroger OAuth lookup for the grocery agent, and `TRVL_MCP_TOKEN` enables the travel agent's TRVL search tools. Everything else in [.env.example](.env.example) is optional.

Portless serves the gateway at `https://agents.localhost`; its first run may ask for `sudo`. Startup migrates `.data/agents.db` (override with `DATABASE_PATH`).

`/live` reports process liveness. `/ready` (alias `/health`) checks the migrated database without calling model providers. `/travel/health` reports degraded while `TRVL_MCP_TOKEN` is missing or TRVL rejects it.

## Checks

~~~sh
make check && make test && make build
~~~

Install golangci-lint v2.15.0 (the version [CI](.github/workflows/ci.yml) uses). Optionally install [hk](https://hk.jdx.dev/) and run `hk install`: it formats and lints on commit and runs the full check sequence on push ([hk.pkl](hk.pkl)).

See [runtime notes](docs/adk-runtime.md), [Railway operations](.railway/README.md), the [roadmap](ROADMAP.md), and [security](SECURITY.md). Licensed under [MIT](LICENSE).
