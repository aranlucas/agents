# Agents

Go gateway that hosts AI agents over AG-UI (CopilotKit's runtime protocol), built on Google's ADK with one SQLite database. Its clients are the mobile apps [agents-mobile](https://github.com/aranlucas/agents-mobile) and [grocery-agent-mobile](https://github.com/aranlucas/grocery-agent-mobile).

## Run locally

You need Go (version from [mise.toml](mise.toml), minimum in [go.mod](go.mod)), Make, and [Portless](https://github.com/vercel-labs/portless) (`npm install -g portless`).

~~~sh
cp .env.example .env
make dev
~~~

Startup needs `APP_ENV`, `GROQ_API_KEY`, and `OPENROUTER_API_KEY`; production also requires `AUTH_AUDIENCE` and `ALLOWED_ORIGINS`. `TRVL_MCP_TOKEN` enables the travel agent's TRVL search tools. Everything else in [.env.example](.env.example) is optional.

Portless serves the gateway at `https://agents.localhost`; its first run may ask for `sudo`. Startup migrates `.data/agents.db` (override with `DATABASE_PATH`).

`/live` reports process liveness. `/ready` (alias `/health`) checks the migrated database without calling model providers. `/travel/health` reports degraded while `TRVL_MCP_TOKEN` is missing or TRVL rejects it.

## Sign-in

The apps sign people in with the shared auth ([sidequest-labs/auth](https://github.com/sidequest-labs/auth), `https://auth.aranlucas.workers.dev`) and call the gateway with its access tokens. Every route except health, capabilities and public agents needs `Authorization: Bearer <token>`, where the token is a JWT the shared auth issued for this gateway's resource: the gateway checks its signature against the shared auth's JWKS, `iss` (`AUTH_ISSUER`, which defaults to the shared auth), `aud` (`AUTH_AUDIENCE`), `exp`, and the `agents:access` scope. Rows belong to the token's `sub`, the shared-auth user ID. In development `AUTH_AUDIENCE` defaults to the development gateway, `https://agents-gateway-development.up.railway.app`.

Grocery and wellness runs may also send `X-Kroger-Access-Token`: a shared-auth token for the shopping MCP (`KROGER_MCP_URL`, scope `mcp:tools`) issued to the same user. The gateway verifies it and the Kroger tools call the shopping MCP with it; Kroger's own tokens stay in the shared auth. Runs without it have no Kroger tools.

Rows created before the move from Clerk are keyed by Clerk user IDs. `LEGACY_USER_IDS_BY_SUB` maps each such person's shared-auth `sub` to their Clerk user ID (`<sub>=user_...`, comma-separated) so they keep their data without rewriting any row.

## Checks

~~~sh
make check && make test && make build
~~~

Install golangci-lint v2.15.0 (the version [CI](.github/workflows/ci.yml) uses). Optionally install [hk](https://hk.jdx.dev/) and run `hk install`: it formats and lints on commit and runs the full check sequence on push ([hk.pkl](hk.pkl)).

See [runtime notes](docs/adk-runtime.md), [Railway operations](.railway/README.md), the [roadmap](ROADMAP.md), and [security](SECURITY.md). Licensed under [MIT](LICENSE).
