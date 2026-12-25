---
name: verify
description: Verify the agents gateway by serving the real HTTP surface locally with a scripted model, a fake grocery server and signed test tokens, then running AG-UI conversations with curl. Use before shipping a change to agents, tools, auth, threads, storage or model providers; skip for docs-only or test-only changes.
---

# Verify the agents gateway

`make check && make test` covers the suites. This serves the production composition (config, migrated SQLite, agents, provider clients, token verifier) and lets you script the model's exact tool calls. The binary refuses any issuer but the shared auth, so `TestVerifyServe` in `internal/gateway/verify_test.go` starts it with local signing keys. No credentials are needed. It needs Go, `jq`, `curl`, `lsof` and `sqlite3`.

Run everything from the repository root in one zsh or bash shell.

## Launch

The run builds a copy of your working tree, without `.env*` and ignored files, with an empty environment and a temporary home folder. The system picks every port, so runs can go side by side. The first build takes several minutes with the repo's worker limits. To keep the Go caches for the next run, set `VERIFY_CACHE` to a folder outside the repository first.

```sh
REPO=$(pwd -P) URL= PID= SUMS= CHECKED=; RUN=$(mktemp -d) && RUN=$(cd "$RUN" && pwd -P) && : > "$RUN/.verify-agents" || RUN=
EVIDENCE=${VERIFY_EVIDENCE:-$(mktemp -d)}; CACHE=${VERIFY_CACHE:-$RUN/cache}
iso() { env -i PATH="$PATH" HOME="${RUN:?}/home" TMPDIR="$RUN/tmp" GOCACHE="$CACHE/build" GOMODCACHE="$CACHE/mod" GOWORK=off GOMAXPROCS=2 GOFLAGS='-p=1 -modcacherw' "$@" < /dev/null; }
run_files() { (cd "$REPO" && comm -23 <(git -c core.quotePath=false ls-files -co --exclude-standard | sort -u) <(git -c core.quotePath=false ls-files -d | sort -u) | awk '/\.env\.(schema|example)$/ || !/(^|\/)\.env[^\/]*$/'); }
run_sums() { run_files | (cd "$REPO" && tr '\n' '\0' | xargs -0 shasum 2> /dev/null); }
gateway() { cd "$RUN/state" && exec env -i PATH="$PATH" HOME="$RUN/home" TMPDIR="$RUN/tmp" VERIFY_DIR="$RUN/state" "$RUN/gateway.test" -test.run='^TestVerifyServe$' -test.timeout=0; }
serve() {
  local i; CHECKED= URL=; rm -f "${RUN:?}/state/url"
  gateway >> "$EVIDENCE/gateway.log" 2>&1 < /dev/null & PID=$!
  for i in $(seq 1 150); do
    [ -s "$RUN/state/url" ] && URL=$(cat "$RUN/state/url") && curl -sf -m 5 "$URL/ready" && echo && return
    kill -0 "$PID" 2> /dev/null || return 1; sleep 0.2
  done; return 1
}
launch() {
  [ -n "$RUN" ] && [ -d "$EVIDENCE" ] && mkdir -p "$RUN/home" "$RUN/tmp" "$RUN/state" "$RUN/app" "$CACHE" && echo '{}' > "$RUN/state/model.json" || return 1
  SUMS=$(run_sums); run_files | tar -C "$REPO" -cf "$RUN/copy.tar" -T - && tar -xf "$RUN/copy.tar" -C "$RUN/app" || return 1
  (cd "$RUN/app" && iso go test -c -o "$RUN/gateway.test" ./internal/gateway && iso go build -o "$RUN/agents" ./cmd/agents) > "$EVIDENCE/build.log" 2>&1 || return 1
  serve
}
printf 'RUN=%q REPO=%q EVIDENCE=%q\n' "$RUN" "$REPO" "$EVIDENCE"; launch; echo "launch $?"
```

`launch 0` means something answers. Doctor proves that it is this build. If not, read `build.log` and `gateway.log` in `$EVIDENCE`, clean up and stop. After an edit, clean up and launch again.

## Doctor

```sh
checks() {
  jq -n 1 > /dev/null && lsof -v > /dev/null 2>&1 && [ -n "$PID" ] && ps -ww -o command= -p "$PID" | grep -qF "${RUN:?}/gateway.test" && echo "gateway runs" &&
    lsof -a -p "$PID" -nP -iTCP:"${URL##*:}" -sTCP:LISTEN > /dev/null && [ "$(lsof -a -p "$PID" -nP -iTCP -sTCP:LISTEN -Fn | grep '^n' | grep -vc '^n127\.0\.0\.1:')" = 0 ] && echo "it owns the port, on loopback only" &&
    [ -n "$SUMS" ] && [ "$SUMS" = "$(run_sums)" ] && echo "build matches the checkout" &&
    [ "$(curl -sf -m 5 "$URL/ready" | jq -r .checks.database)" = ok ] && echo "database is ready" &&
    [ "$(curl -sf -m 5 -H "Authorization: Bearer $(cat "$RUN/state/alice.token")" "$URL/session")" = '{"sub":"alice"}' ] && echo "tokens work"
}
doctor() { CHECKED=; [ -d "$EVIDENCE" ] || { echo "STOP: Launch did not run"; return 1; }; checks > "$EVIDENCE/doctor.txt" 2>&1 && CHECKED=$RUN; cat "$EVIDENCE/doctor.txt"; [ -n "$CHECKED" ] || { echo "STOP: Doctor failed"; return 1; }; }
doctor
```

Expect all five lines. The checks stop at the first that fails, and every helper below refuses to run until all have passed.

## Helpers

```sh
gate() { [ -n "$RUN" ] && [ "$CHECKED" = "$RUN" ] || { echo "STOP: Doctor has not passed" >&2; return 1; }; }
api() { gate || return 1; local who=$1 route=$2; shift 2; curl -s -m 60 -w '\n%{http_code}\n' -H "Authorization: Bearer $(cat "$RUN/state/$who.token")" "$URL$route" "$@" | tee -a "$EVIDENCE/http.log"; }
script_model() { gate && printf '%s\n' "$1" > "$RUN/state/model.json"; }
turn() {
  local who=$1 agent=$2 thread=$3 text=$4; shift 4
  api "$who" "/agent/$agent/run" -d "$(jq -nc --arg t "$thread" --arg r "$(uuidgen)" --arg m "$text" '{threadId:$t,runId:$r,messages:[{id:$r,role:"user",content:$m}]}')" "$@" |
    jq -Rr 'def flat: (fromjson? // .) | walk(if type == "object" then to_entries | sort_by(.key) | from_entries else . end) | if type == "string" then . else tojson end;
      if startswith("data: ") then .[6:] | fromjson | select(.type | test("^RUN_|TOOL_CALL_RESULT|TEXT_MESSAGE_CONTENT")) | [.type, .code, ((.content // .delta // .message // empty) | flat)] | map(select(. != null)) | join(" ") else select(. != "" and . != "200") end' | paste -sd'|' - | sed 's/|/ | /g'
}
state_of() { api "$1" "/$2/agents/state" -d "$(jq -nc --arg t "$3" '{threadId:$t}')" | head -1 | jq -c "$4"; }
want() { gate || return 1; local line="ok $1: $3"; [ "$2" = "$3" ] || line="FAILED $1: want [$2] got [$3]"; printf '%s\n' "$line" | tee -a "$EVIDENCE/results.txt"; [ "$2" = "$3" ]; }
```

- `turn WHO AGENT THREAD TEXT` sends one message and prints the events that matter. Agents are `travel`, `grocery`, `fitness` and `wellness`; people are `alice` and `bob`.
- `script_model` sets what the model does next: `calls` run one per step, then `text` is the answer. `"status":500` fails the provider and `"delay_ms"` keeps the run open.
- `want NAME EXPECTED ACTUAL` compares. Any `FAILED` line is a finding.

## Drive

[features/README.md](features/README.md) lists each feature. Run the files your change touches, or all of them for a change to shared code, storage, config or auth. Then call the tool you changed through its agent and try to break it.

## Evidence

`$EVIDENCE` keeps the `want` lines (`results.txt`), all answers (`http.log`) and both logs. `$RUN/state` holds the database `agents.db`, every request the model got (`model.jsonl`) and every grocery call (`grocery.jsonl`); Clean up copies the last two.

## Clean up

```sh
named() { ps -axww -o pid=,command= | RUN_DIR="${RUN:?}/" OWN=$(ps -ww -o command= -p $$) awk -v dad="$PPID" '{ pid = $1; sub(/^ *[0-9]+ +/, ""); if (index($0, ENVIRON["RUN_DIR"]) && $0 != ENVIRON["OWN"] && pid != dad) print pid }'; }
inside() { lsof -a -u "$(id -u)" -d cwd -Fpn 2> /dev/null | RUN_DIR="${RUN:?}/" awk -v own=$$ '/^p/ { pid = substr($0, 2) } /^n/ && index(substr($0, 2) "/", ENVIRON["RUN_DIR"]) == 1 && pid != own { print pid }'; }
mine() { (cd / && { named; inside; } | sort -u); }
cleanup() {
  local i; CHECKED=; [ -n "$RUN" ] && [ -f "$RUN/.verify-agents" ] && ps -p $$ > /dev/null && lsof -v > /dev/null 2>&1 || { echo "STOP: nothing cleaned. Paste the RUN= line that Launch printed, then this block"; return 1; }
  for i in 1 2 3 4 5 6 7 8 9 10; do [ -z "$(mine)" ] && break; mine | xargs kill 2> /dev/null; sleep 0.5; done
  mine | xargs kill -9 2> /dev/null; sleep 0.2; [ -z "$(mine)" ] || { echo "STOP: still running: $(mine)"; return 1; }
  echo "all processes stopped"; find "$RUN/state" -name "*.jsonl" -exec cp {} "$EVIDENCE" \; 2> /dev/null
  rm -rf "${RUN:?}" && echo "run folder removed"; ls "$EVIDENCE"; echo "evidence: $EVIDENCE"; git --no-optional-locks -C "$REPO" status --short
}
cleanup
```

Expect `all processes stopped`, `run folder removed` and only your own changes. It finds every process whose command names the run folder or that works in it, so it also works after a crash or Ctrl-C. In a new shell, paste the `RUN=` line that Launch printed first. Keep `$EVIDENCE`.

## Report

Give each `want` line, the stream that proves the result and the evidence path. If the gateway did not start, quote `gateway.log`. State that the model, the grocery server and the signing keys were fakes. Real models, TRVL, Kroger, Brave and Railway stay unverified. `make recall` calls paid models and the `railway-*` targets touch deployments, so both need the user's go-ahead.
