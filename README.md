# Agents

Go gateway that hosts AI agents over AG-UI (CopilotKit's runtime protocol), built on Google's ADK with one SQLite database. Its clients are the mobile apps [agents-mobile](https://github.com/aranlucas/agents-mobile) and [grocery-agent-mobile](https://github.com/aranlucas/grocery-agent-mobile).

## Run locally

You need Go (version from [mise.toml](mise.toml), minimum in [go.mod](go.mod)), Make, and [Portless](https://github.com/vercel-labs/portless) (`npm install -g portless`).

~~~sh
make dev
~~~

`make dev` runs through [Varlock](https://varlock.dev), which checks the variables in [.env.schema](.env.schema) and gets the keys from Infisical with `devsecrets` (set up in the homelab repo). Without `devsecrets`, run `NO_DEVSECRETS=true make dev` and put the keys in your environment or an ignored `.env.local`.

Startup needs `APP_ENV`, `GROQ_API_KEY`, and `ZEROROUTER_API_KEY`; production also requires `AUTH_AUDIENCE` and `ALLOWED_ORIGINS`. `TRVL_MCP_CLIENT_SECRET` enables the travel agent's TRVL search tools. Everything else in the schema is optional.

To run without paid keys, set `NO_DEVSECRETS=true`, dummy values for both keys, and `MODEL_BASE_URL` to an OpenAI-compatible server on localhost. Every provider then uses that server: travel calls `/chat/completions`, the other agents `/responses`. Startup refuses `MODEL_BASE_URL` in any other environment.

Portless serves the gateway at `https://agents.localhost`; its first run may ask for `sudo`. Startup migrates `.data/agents.db` (override with `DATABASE_PATH`).

`/live` reports process liveness. `/ready` (alias `/health`) checks the migrated database without calling model providers. `/travel/health` reports degraded while `TRVL_MCP_CLIENT_SECRET` is missing or the sign-in is rejected.

## Streaming and failover

Run one gateway replica per SQLite volume. Live replay and stop requests use process memory. After a restart, reconnect loads the saved ADK session and the next run can start immediately. An interrupted generation cannot resume across deployments.

The gateway forwards text as it arrives. Set `AGUI_STREAM_SMOOTHING=true` locally to restore paced chunks. With a configured fallback, the primary gets 30 seconds to produce text or a tool call. Once output starts, the gateway never switches providers mid-answer.

## Shared facts

Tell one agent something lasting, such as "remember I'm allergic to shellfish" or "we're away 3-9 March", and the other three know it too. Ask any agent what it remembers about you, or to forget something, whichever agent saved it.

Facts are rows in `user_facts` keyed like all other user data, so they outlive the conversation they came from. A person has at most 30, each up to 200 characters, and an optional last day after which the fact stops applying. An agent must quote the person's own message to save one. Saved facts are added to each model request as a user-role data message, never to the system instruction or the conversation history. Suggestions read them but cannot save or forget them, and anonymous callers have none. The tools and prompts are in [internal/userfacts](internal/userfacts).

## Sign-in

The apps sign people in with the shared auth ([sidequest-labs/auth](https://github.com/sidequest-labs/auth), `https://auth.aranlucas.workers.dev`) and call the gateway with its access tokens. Every route except health, capabilities and public agents needs `Authorization: Bearer <token>`, where the token is a JWT the shared auth issued for this gateway's resource: the gateway checks its signature against the shared auth's JWKS, `iss` (`AUTH_ISSUER`, pinned to https://auth.aranlucas.workers.dev/api/auth), `aud` (`AUTH_AUDIENCE`), `exp`, and the `agents:access` scope. Rows belong to the token's `sub`, the shared-auth user ID. In development `AUTH_AUDIENCE` defaults to the development gateway, `https://agents-gateway-development.up.railway.app`.

Grocery and wellness runs may also send `X-Kroger-Access-Token`: a shared-auth token for the shopping MCP (`KROGER_MCP_URL`, scope `mcp:tools`) issued to the same user. The gateway verifies it and the Kroger tools call the shopping MCP with it; Kroger's own tokens stay in the shared auth. Runs without it have no Kroger tools and cannot save groceries: lists, recipes, pantry and households live in the shopping MCP, where the app reads them too ([saved groceries](docs/saved-groceries.md)).

Rows created before the move from Clerk are keyed by Clerk user IDs. `LEGACY_USER_IDS_BY_SUB` maps each such person's shared-auth `sub` to their Clerk user ID (`<sub>=user_...`, comma-separated) so they keep their data without rewriting any row.

**Before cutover**, provision each returning person in Auth and independently confirm both immutable IDs. Do not match by email. Set the proposed LEGACY_USER_IDS_BY_SUB privately in your shell. Run `go run ./cmd/checkmapping /path/to/offline-snapshot.sqlite` on a consistent, isolated backup. It opens SQLite read-only, checks the identity columns for missing or unmapped users and conflicting destination rows, and reports counts without printing IDs. It cannot check membership in the remote Auth service. Correct every conflict before continuing. Repeat with `go run ./cmd/checkmapping --apply /private/new.env /path/to/offline-snapshot.sqlite` to create a new mode-0600 file. Copy its value to Railway before starting the new gateway. Keep it for as long as legacy data exists. Repeated validation never changes rows or overwrites a file. Shared subjects beginning with `user_` or `anon:` and the `anonymous` principal are reserved.

GET /session requires a verified gateway bearer and returns only the shared subject. If the app includes a separate shopping grant, the gateway also checks that its subject matches. Public registration is closed. An operator in the Auth repo sets D1_ACCOUNT_ID, D1_DATABASE_ID and D1_API_TOKEN and runs `pnpm run create-user member@example.test "Member"` for each new member, sharing the generated password privately.


## Checks

~~~sh
make check && make test && make build
~~~

Install golangci-lint v2.16.0, the version [CI](.github/workflows/ci.yml) uses; `mise install` does this from [mise.toml](mise.toml). Optionally install [hk](https://hk.jdx.dev/) and run `hk install`: it formats and lints on commit and runs the full check sequence on push ([hk.pkl](hk.pkl)).

See [runtime notes](docs/adk-runtime.md), [Railway operations](.railway/README.md), the [roadmap](ROADMAP.md), and [security](SECURITY.md). Licensed under [MIT](LICENSE).
