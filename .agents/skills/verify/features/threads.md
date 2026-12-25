# Threads

A person's conversations are kept. They can list them, open one again, stop a running one and delete one.

## Sub-features

- List and reopen, also after the gateway restarted.
- Stop a run, and refuse a second run in the same thread.
- Delete, which only the owner can do.

## How to get to it (user POV)

The thread list in the app: open a thread, press stop while an answer runs, or delete it.

## Driving it with curl

Preconditions: [the common ones](README.md#preconditions-for-every-file).

1. Make a thread, then restart the gateway. Doctor passes again, and the thread and its state are still there.

   ```sh
   script_model '{"calls":[{"name":"set_trip_meta","arguments":{"destination":"Oslo","start_date":"2027-06-01","end_date":"2027-06-02","travelers":1,"budget_usd":900,"headline":""}}],"text":"Oslo is set."}'
   turn alice travel keep 'Plan Oslo'
   threads_of() { api "$1" '/threads?agentId=travel' | head -1 | jq -c '[.threads[] | select(.id == "keep") | [.id, .name]]'; }
   gate && kill "$PID" && wait "$PID"; serve && doctor
   want "listed after a restart" '[["keep","Plan Oslo"]]' "$(threads_of alice)"
   want "state after a restart" '"Oslo"' "$(state_of alice travel keep .state.destination)"
   ```

2. Reopen it. The app gets the messages and the state, and the model is not called.

   ```sh
   count() { wc -l < "$RUN/state/model.jsonl" | tr -d ' '; }
   BEFORE=$(count)
   want "reopened" '["Plan Oslo","Oslo is set."]' "$(api alice /agent/travel/connect -d '{"threadId":"keep","runId":"again"}' | sed -n 's/^data: //p' | jq -c 'select(.type == "MESSAGES_SNAPSHOT") | [.messages[] | select(.role != "tool") | .content // empty]')"
   want "no model call" "$BEFORE" "$(count)"
   ```

3. Start a slow run, start a second one in the same thread, then stop the first.

   ```sh
   script_model '{"delay_ms":20000,"text":"Too late."}'
   gate && { turn alice travel slow 'Take your time' > "$EVIDENCE/slow.txt" & SLOW=$! ; for i in $(seq 1 50); do grep -q 'Take your time' "$RUN/state/model.jsonl" && break; sleep 0.1; done; }
   want "second run refused" '{"error":"Failed to run agent","message":"Thread already running"} 500' "$(api alice /agent/travel/run -d '{"threadId":"slow","runId":"two","messages":[{"id":"1","role":"user","content":"Hi"}]}' | jq -RcS 'fromjson' | paste -sd' ' -)"
   want "bob cannot stop it" false "$(api bob /agent/travel/stop/slow -X POST | head -1 | jq .stopped)"
   want "stopped" true "$(api alice /agent/travel/stop/slow -X POST | head -1 | jq .stopped)"
   gate && wait "$SLOW"; want "the late answer never came" 0 "$(grep -c 'Too late' "$EVIDENCE/slow.txt")"
   ```

4. Delete the thread as bob, then as alice.

   ```sh
   want "bob deletes nothing" false "$(api bob /threads/keep -X DELETE -d '{"agentId":"travel"}' | head -1 | jq .deleted)"
   want "still there" '[["keep","Plan Oslo"]]' "$(threads_of alice)"
   want "alice deletes it" true "$(api alice /threads/keep -X DELETE -d '{"agentId":"travel"}' | head -1 | jq .deleted)"
   want "gone from the list" '[]' "$(threads_of alice)"
   want "state is gone" false "$(state_of alice travel keep .threadExists)"
   ```

## Gotchas

- `serve` picks a new port and new tokens, so Doctor has to pass again.
- Deleting answers 200 for a thread you do not have. Read `deleted`, not the status.
