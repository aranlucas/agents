---
name: verify
description: Verify the agents gateway by serving the real HTTP surface locally with a scripted model, a fake grocery server and signed test tokens, then running AG-UI conversations with curl. Use before shipping a change to agents, tools, auth, threads, storage or model providers; skip for docs-only or test-only changes.
---

# Verify the agents gateway

`make check && make test` covers the suites. This serves the production composition (config, migrated SQLite, agents, provider clients, token verifier) and lets you script the model's exact tool calls. The binary refuses any issuer but the shared auth, so `TestVerifyServe` in `internal/gateway/verify_test.go` starts it with local signing keys. No credentials are needed. It needs Go, `jq`, `curl`, `lsof` and `sqlite3`.

Run everything from the repository root in one zsh or bash shell.

## Run checks

Define these functions before Launch. For cleanup in a new shell, paste the printed assignments and define these functions again.

```sh
valid_run() {
  case "${EVIDENCE-}/" in "${RUN-}/"*) return 1 ;; esac
  [ -n "$REPO" ] && [ -e "$REPO/.git" ] && [ "$RUN" != "$REPO" ] && [ "$RUN" != / ] &&
    [ -d "$RUN" ] && [ "$(cd "$RUN" && pwd -P)" = "$RUN" ] && [ -d "$EVIDENCE" ] &&
    [ "$(cd "$EVIDENCE" && pwd -P)" = "$EVIDENCE" ] && [ -f "$RUN/.verify-agents" ] && [ ! -L "$RUN/.verify-agents" ] &&
    printf '%s\n' "$RUN" "$REPO" "$EVIDENCE" | cmp -s - "$RUN/.verify-agents"
}
start_owned() { cd "$RUN/state" && exec sh -c 'echo "$$" >&9 && exec "$@"' sh "$@"; }
saved_pid() {
  local p=0
  if [ -e "$RUN/$1.pid" ]; then
    p=$(cat "$RUN/$1.pid") || return 1
    case "$p" in ""|0*|*[^0-9]*) return 1 ;; esac
  fi
  [ "${2:-$p}" = "$p" ] && echo "$p"
}
inspect_run() {
  local procs folders uid app
  valid_run && app=$(saved_pid gateway "${PID-}") || return 1
  uid=$(id -u) && [ -n "$uid" ] && procs=$(ps -axww -o pid=,command=) &&
    folders=$(lsof -a -u "$uid" -d cwd,9 -Fpn 2>/dev/null) || return 1
  printf '%s\n== folders\n%s\n' "$procs" "$folders" | RUN_DIR="$RUN/" awk -v me="$$" -v app="$app" '
    BEGIN { r = ENVIRON["RUN_DIR"] }
    /^== folders$/ { dirs = 1; next }
    !dirs { p = $1; sub(/^ *[0-9]+ +/, ""); cmd[p] = $0; nc++; if (index($0, r)) hit[p] = 1; next }
    /^p/ { p = substr($0, 2); next }
    /^f/ { fd = substr($0, 2); next }
    /^n/ { n = substr($0, 2); if (fd == "cwd") { cwd[p] = n; nd++ } if (fd == 9) file[p] = n; if (index(n "/", r) == 1) hit[p] = 1 }
    END {
      if (!cmd[me] || !cwd[me] || nc < 2 || nd < 2) exit 1
      if (app && (app in cmd || app in cwd)) hit[app] = 1
      for (p in hit) {
        if (p == me) continue
        if (cwd[p] != r "state") exit 1
        if (p == app && file[p] == r "gateway.pid" && index(cmd[p], r "gateway.test -test.run=") == 1) print p
        else exit 1
      }
    }'
}
listens() {
  local sockets
  [ -n "$1" ] && sockets=$(lsof -a -p "$1" -nP -iTCP -sTCP:LISTEN -Fn) &&
    printf '%s\n' "$sockets" | awk -v want="n127.0.0.1:${2##*:}" '$0 == want { ok = 1 } /^n/ && !/^n127[.]0[.]0[.]1:/ { bad = 1 } END { exit !(ok && !bad) }'
}
stop_gateway() {
  local live
  live=$(inspect_run) || return 1
  [ -n "$PID" ] && printf '%s\n' "$live" | grep -qx "$PID" || return 1
  kill "$PID" || return 1; wait "$PID" 2>/dev/null || :
  live=$(inspect_run) || return 1
  [ -z "$live" ]
}
```

## Launch

The run builds a copy of your working tree, without `.env*` and ignored files, with an empty environment and a temporary home folder. The system picks every port, so runs can go side by side. The first build takes several minutes with the repo's worker limits. To keep the Go caches for the next run, set `VERIFY_CACHE` to a folder outside the repository first.

```sh
REPO=$(pwd -P) CHECKED= URL= PID= SUMS=
EVIDENCE=${VERIFY_EVIDENCE:-$(mktemp -d)}
RUN=$(mktemp -d) && [ -n "$RUN" ] && RUN=$(cd "$RUN" && pwd -P) &&
  [ -n "$EVIDENCE" ] && EVIDENCE=$(cd "$EVIDENCE" && pwd -P) &&
  [ "$RUN" != "$REPO" ] && [ "$RUN" != / ] &&
  printf '%s\n' "$RUN" "$REPO" "$EVIDENCE" > "$RUN/.verify-agents" || RUN=
CACHE=${VERIFY_CACHE:-$RUN/cache}
iso() { env -i PATH="$PATH" HOME="${RUN:?}/home" TMPDIR="$RUN/tmp" GOCACHE="$CACHE/build" GOMODCACHE="$CACHE/mod" GOWORK=off GOMAXPROCS=2 GOFLAGS='-p=1 -modcacherw' "$@" < /dev/null; }
run_files() { (cd "$REPO" && comm -23 <(git -c core.quotePath=false ls-files -co --exclude-standard | sort -u) <(git -c core.quotePath=false ls-files -d | sort -u) | awk '/\.env\.(schema|example)$/ || !/(^|\/)\.env[^\/]*$/'); }
run_sums() { run_files | (cd "$REPO" && tr '\n' '\0' | xargs -0 shasum 2> /dev/null); }
gateway() { start_owned env -i PATH="$PATH" HOME="$RUN/home" TMPDIR="$RUN/tmp" VERIFY_DIR="$RUN/state" "$RUN/gateway.test" -test.run='^TestVerifyServe$' -test.timeout=0; }
serve() {
  local i; valid_run || return 1; CHECKED= URL=; rm -f "${RUN:?}/state/url"
  gateway 9> "$RUN/gateway.pid" >> "$EVIDENCE/gateway.log" 2>&1 < /dev/null & PID=$!
  for i in $(seq 1 150); do
    [ -s "$RUN/state/url" ] && URL=$(cat "$RUN/state/url") && curl -sf -m 5 "$URL/ready" && echo && return
    kill -0 "$PID" 2> /dev/null || return 1; sleep 0.2
  done; return 1
}
launch() {
  valid_run && mkdir -p "$RUN/home" "$RUN/tmp" "$RUN/state" "$RUN/app" "$CACHE" && echo '{}' > "$RUN/state/model.json" || return 1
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
  local live
  live=$(inspect_run) && printf '%s\n' "$live" | grep -qx "$PID" && echo "gateway runs" &&
    listens "$PID" "$URL" && echo "it owns the port, on loopback only" &&
    [ -n "$SUMS" ] && [ "$SUMS" = "$(run_sums)" ] && echo "build matches the checkout" &&
    [ "$(curl -sf -m 5 "$URL/ready" | jq -r .checks.database)" = ok ] && echo "database is ready" &&
    [ "$(curl -sf -m 5 -H "Authorization: Bearer $(cat "$RUN/state/alice.token")" "$URL/session")" = '{"sub":"alice"}' ] && echo "tokens work"
}
doctor() { CHECKED=; valid_run || { echo "STOP: Launch did not run"; return 1; }; checks > "$EVIDENCE/doctor.txt" 2>&1 && CHECKED=$RUN; cat "$EVIDENCE/doctor.txt"; [ -n "$CHECKED" ] || { echo "STOP: Doctor failed"; return 1; }; }
doctor
```

Expect all five lines. The checks stop at the first that fails, and every helper below refuses to run until all have passed.

## Helpers

```sh
gate() { valid_run && [ "$CHECKED" = "$RUN" ] || { echo "STOP: Doctor has not passed" >&2; return 1; }; }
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
cleanup() {
  local live p i; CHECKED=
  for i in 1 2 3 4 5 6 7 8 9 10; do
    live=$(inspect_run) || return 1
    [ -n "$live" ] || break
    while read -r p; do kill "$p" || return 1; done <<< "$live"
    sleep 0.5
  done
  live=$(inspect_run) && [ -z "$live" ] || return 1
  echo "all processes stopped"
  if [ -d "$RUN/state" ]; then for p in model grocery; do [ ! -f "$RUN/state/$p.jsonl" ] || cp "$RUN/state/$p.jsonl" "$EVIDENCE/" || return 1; done; fi
  valid_run && rm -rf "${RUN:?}" && echo "run folder removed" && ls "$EVIDENCE" &&
    echo "evidence: $EVIDENCE" && git --no-optional-locks -C "$REPO" status --short
}
cleanup
```

If inspection fails or an unexpected process uses the run, stop and keep the folder. The server keeps its PID file open on descriptor 9, even if Launch is interrupted. Expect the run folder to disappear, evidence to remain and only your own changes in Git.

## Report

Give each `want` line, the stream that proves the result and the evidence path. If the gateway did not start, quote `gateway.log`. State that the model, the grocery server and the signing keys were fakes. Real models, TRVL, Kroger, Brave and Railway stay unverified. `make recall` calls paid models and the `railway-*` targets touch deployments, so both need the user's go-ahead.
