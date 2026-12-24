---
name: verify
description: Verify the agents gateway by serving the real HTTP surface locally with a scripted model and signed test tokens, then running AG-UI conversations with curl. Use before shipping a change to agents, tools, auth, threads, storage or model providers; skip for docs-only or test-only changes.
---

# Verify the agents gateway

`make check && make test` covers the suites. This serves the production composition (config, migrated SQLite, agents, provider clients, token verifier) and lets you script the model's exact tool calls. The binary refuses any issuer but the shared auth, so `TestVerifyServe` in `internal/gateway/verify_test.go` starts it with local signing keys. No credentials are needed.

## Launch

Run from the repository root, in one shell. Port 8791 must be free.

```sh
export GOMAXPROCS=2 GOFLAGS=-p=1
OUT=$(mktemp -d); echo '{}' > $OUT/model.json
go test -c -o $OUT/gateway.test ./internal/gateway
serve() { VERIFY_SERVE=127.0.0.1:8791 VERIFY_DIR=$OUT $OUT/gateway.test -test.run='^TestVerifyServe$' -test.timeout=0 >> $OUT/gateway.log 2>&1 & GATEWAY=$!; }
serve
curl -s --retry 40 --retry-delay 1 --retry-connrefused http://127.0.0.1:8791/ready
```

Ready when `/ready` returns `"checks":{"database":"ok"}`. The database is `$OUT/agents.db`. Each start writes fresh `alice`, `bob`, `expired` and `no-scope` tokens to `$OUT`.

```sh
api() { local who=$1 route=$2; shift 2; curl -s -w '\n%{http_code}\n' -H "Authorization: Bearer $(cat $OUT/$who.token)" "http://127.0.0.1:8791$route" "$@"; }
# say <who> <agent> <thread>: one run, printing results and errors
say() {
  api $1 /agent/$2/run -d "{\"threadId\":\"$3\",\"runId\":\"$(uuidgen)\",\"messages\":[{\"id\":\"$(uuidgen)\",\"role\":\"user\",\"content\":\"go\"}]}" |
    grep -E '^[0-9]|TOOL_CALL_RESULT|TEXT_MESSAGE_CONTENT|RUN_'
}
```

## Drive

`model.json` is read on every model request: `calls` run one per step, then `text` is the answer. `"status":500` fails the provider. Agents are `travel`, `grocery`, `fitness` and `wellness`; travel uses Chat Completions, the others Responses.

1. Auth: `api alice /session` is 200 with `"sub":"alice"`. `api expired /session` and `api no-scope /session` are 401.
2. A tool call streams and is saved. Expect `{"ok":true}`, `Lisbon is set.` and `RUN_FINISHED`, then `"destination":"Lisbon"` in the state. The same state request as `bob` returns `"threadExists":false`.

   ```sh
   cat > $OUT/model.json <<'JSON'
   {"calls":[{"name":"set_trip_meta","arguments":{"destination":"Lisbon","start_date":"2027-05-01","end_date":"2027-05-04","travelers":2,"budget_usd":1500,"headline":"Long weekend"}}],"text":"Lisbon is set."}
   JSON
   say alice travel trip
   api alice /travel/agents/state -d '{"threadId":"trip"}'
   api bob /travel/agents/state -d '{"threadId":"trip"}'
   ```

3. State survives a restart, and another user cannot delete it: `api bob` below leaves alice's thread in place, `api alice` removes it.

   ```sh
   kill $GATEWAY; wait $GATEWAY; serve
   curl -s --retry 40 --retry-delay 1 --retry-connrefused http://127.0.0.1:8791/ready
   api bob /threads/trip -X DELETE -d '{"agentId":"travel"}'
   api alice '/threads?agentId=travel'
   api alice /threads/trip -X DELETE -d '{"agentId":"travel"}'
   api alice '/threads?agentId=travel'
   ```

4. Call the tool you changed through its agent, then break it: arguments the handler must reject (`end_date` before `start_date` gives `invalid_dates` and leaves saved state alone), a tool the agent lacks (`no_such_tool`), a provider failure (`{"status":500}` ends in `RUN_ERROR` with no provider detail), a second run on the same thread, and a body of `{bad` (400).

Grocery saves need a grocery MCP server. Start one that speaks the real protocol with no real account behind it, such as the local Worker in grocery-shopping-mcp's verify skill, then run `serve` with `VERIFY_KROGER_MCP_URL` set to its URL and add `-H "X-Kroger-Access-Token: $(cat $OUT/alice-kroger.token)"` to the run. That token is signed by this harness, so a server that checks signatures needs a proxy that swaps in its own. Never point it at production.

For startup or config changes, run the binary too. `APP_ENV=production` with `MODEL_BASE_URL` set must exit 1:

```sh
go build -o $OUT/agents ./cmd/agents
env -i HOME=$HOME PATH=$PATH APP_ENV=production MODEL_BASE_URL=http://127.0.0.1:9/v1 GROQ_API_KEY=x ZEROROUTER_API_KEY=x DATABASE_PATH=$OUT/prod.db $OUT/agents; echo "exit $?"
```

## Clean up

```sh
kill $GATEWAY
```

## Report

Give each command, its status and the stream line that proves the result. If the gateway did not start, quote `$OUT/gateway.log`. State that the model and the signing keys were fakes. Real models, TRVL, Kroger, Brave and Railway stay unverified. `make recall` calls paid models and the `railway-*` targets touch deployments, so both need the user's go-ahead.
