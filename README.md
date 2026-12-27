# Agents

[Check gateway readiness](https://agents.lucasarango.space/ready) · [Mobile client](https://github.com/aranlucas/agents-mobile) · [Grocery client](https://github.com/aranlucas/grocery-agent-mobile)

The gateway streams agent sessions to both mobile apps over AG-UI, CopilotKit’s runtime protocol. It runs Google’s Agent Development Kit in Go and keeps state in one SQLite database.

Use `/ready` to check the service. Configure `AUTH_AUDIENCE` with the resource identifier registered in shared Auth. The mobile client must request that same audience.

![A small switchboard routes three colored cables to a plane, a basket and a heart.](docs/images/cover.jpg)

## Run locally

You need Go (version from [mise.toml](mise.toml)), Make, and [Portless](https://github.com/vercel-labs/portless) (`npm install -g portless`).

~~~sh
make dev
~~~

Portless serves the gateway at `https://agents.localhost`; its first run may ask for `sudo`. Startup migrates `.data/agents.db` (override with `DATABASE_PATH`).

Use `make dev` for local development with Railway variables in your shell. It clears the Railway deployment markers for that process. The deployed binary requires `APP_ENV=production` on Railway, including in a staging environment.

`make dev` checks the variables in [.env.schema](.env.schema) with [Varlock](https://varlock.dev) and gets the keys from Infisical with Varlock's plugin, using a login in the macOS Keychain (set up in the homelab repo). Without that login, run `NO_INFISICAL=true make dev` and put the keys in your environment or an ignored `.env.local`.

- Required: `APP_ENV`, `GROQ_API_KEY`, `ZEROROUTER_API_KEY`; in production also `AUTH_AUDIENCE` and `ALLOWED_ORIGINS`.
- `TRVL_MCP_CLIENT_SECRET` enables the travel agent's search tools. Without it `/travel/health` reports degraded.
- To run without paid keys, set `NO_INFISICAL=true`, use dummy values for both keys and point `MODEL_BASE_URL` at an OpenAI-compatible server on localhost. Startup refuses `MODEL_BASE_URL` in any other environment.

## Sign-in

Every route except health, capabilities and public agents needs an access token from [shared Auth](https://auth.lucasarango.space/) for this gateway's audience, with the `agents:access` scope. Grocery and wellness runs may also send `X-Kroger-Access-Token`, a shared-auth token for the shopping MCP (scope `mcp:tools`) issued to the same user; without it they have no Kroger tools.

Public registration is closed. An operator in the auth repo sets `D1_ACCOUNT_ID`, `D1_DATABASE_ID` and `D1_API_TOKEN`, runs `pnpm run create-user member@example.test "Member"`, and shares the generated password privately.

`LEGACY_USER_IDS_BY_SUB` maps a shared-auth `sub` to the Clerk user ID that owns that person's older rows (`<sub>=user_...`, comma-separated). Keep it for as long as legacy data exists. Before changing it, confirm both IDs independently (never match by email) and run `go run ./cmd/checkmapping /path/to/offline-snapshot.sqlite` on an isolated backup; `--apply /private/new.env` writes the checked value to a new private file.

## Checks

~~~sh
make check && make test && make build
~~~

`mise install` installs the golangci-lint version CI uses. Optionally run `hk install` for the git hooks in [hk.pkl](hk.pkl).

Deployment: [Railway operations](.railway/README.md). Run one replica per SQLite volume. See also [security](SECURITY.md). Licensed under [MIT](LICENSE).
