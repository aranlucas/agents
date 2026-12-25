# Conversations

A signed-in person sends a message to one agent. The agent streams AG-UI events, calls its tools and saves the thread's state.

## Sub-features

- Only a valid token with the gateway's scope gets in.
- A tool call changes the state, and only its owner can read it.
- Bad arguments, unknown tools and provider failures end cleanly and leave the state alone.

## How to get to it (user POV)

Open an agent in the web or mobile app, sign in, and send a message.

## Driving it with curl

Preconditions: [the common ones](README.md#preconditions-for-every-file).

1. Sign in with a good, an expired and an under-scoped token. Only the first is accepted.

   ```sh
   want "valid token" '{"sub":"alice"} 200' "$(api alice /session | paste -sd' ' -)"
   want "expired token" '{"detail":"Unauthorized"} 401' "$(api expired /session | paste -sd' ' -)"
   want "token without the scope" '{"detail":"Unauthorized"} 401' "$(api no-scope /session | paste -sd' ' -)"
   ```

2. Ask for a trip. The tool result and the answer stream, the state is saved for alice only, and the model got her words.

   ```sh
   script_model '{"calls":[{"name":"set_trip_meta","arguments":{"destination":"Lisbon","start_date":"2027-05-01","end_date":"2027-05-04","travelers":2,"budget_usd":1500,"headline":"Long weekend"}}],"text":"Lisbon is set."}'
   want "trip turn" 'RUN_STARTED | TOOL_CALL_RESULT {"ok":true} | TEXT_MESSAGE_CONTENT Lisbon is set. | RUN_FINISHED' "$(turn alice travel trip 'Three sunny days in Lisbon')"
   want "saved trip" '["Lisbon","2027-05-01",2,1500,"drafting"]' "$(state_of alice travel trip '.state | [.destination, .start_date, .travelers, .budget_usd, .status]')"
   want "bob sees no thread" '[false,{}]' "$(state_of bob travel trip '[.threadExists, .state]')"
   want "model got the message" 2 "$(grep -c 'Three sunny days in Lisbon' "$RUN/state/model.jsonl")"
   ```

3. Send dates in the wrong order. The tool refuses, and the saved trip does not change.

   ```sh
   script_model '{"calls":[{"name":"set_trip_meta","arguments":{"destination":"Porto","start_date":"2027-05-04","end_date":"2027-05-01","travelers":2,"budget_usd":1500,"headline":"x"}}],"text":"Sorry."}'
   want "dates refused" '"code":"invalid_dates"' "$(turn alice travel trip 'Porto instead' | grep -o '"code":"[a-z_]*"')"
   want "trip is unchanged" '["Lisbon","2027-05-04"]' "$(state_of alice travel trip '.state | [.destination, .end_date]')"
   ```

4. Fail the provider. The person gets a short message without provider detail.

   ```sh
   script_model '{"status":500}'
   want "provider failure" 'RUN_STARTED | RUN_ERROR provider_http the model provider is unavailable; try again shortly' "$(turn alice travel broken 'Hello')"
   ```

5. Call a tool that this agent lacks, and send a body that is not JSON.

   ```sh
   script_model '{"calls":[{"name":"no_such_tool","arguments":{}}],"text":"Done."}'
   want "unknown tool" 1 "$(turn alice travel unknown 'Hello' | grep -c 'no tool with that name is available.*RUN_FINISHED')"
   want "bad body" '{"error":"invalid_agui_input"} 400' "$(api alice /agent/travel/run -d '{bad' | paste -sd' ' -)"
   ```

6. Every agent answers.

   ```sh
   script_model '{"text":"Hello."}'
   for name in travel grocery fitness wellness; do want "$name answers" 'RUN_STARTED | TEXT_MESSAGE_CONTENT Hello. | RUN_FINISHED' "$(turn alice $name "hi-$name" 'Hi')"; done
   ```

7. Add days to a trip. A day that hides another day's heading in its plan or its theme is refused, and the next one still fits.

   ```sh
   script_model '{"calls":[{"name":"write_itinerary","arguments":{"summary":"Beach days","flights":"","body":"## Day 1: Old town\n\n- 09:00 — Coffee\n\n## Day 3: Beach\n\n- 10:00 — Swim"}},{"name":"add_day","arguments":{"day_number":2,"theme":"Museum","plan":"- 10:00 — Art\n\n## Day 3: Again"}},{"name":"add_day","arguments":{"day_number":2,"theme":"Museum\n## Day 3: Again","plan":"- 10:00 — Art"}},{"name":"add_day","arguments":{"day_number":4,"theme":"Home","plan":"- 11:00 — Train"}}],"text":"Done."}'
   want "hidden days refused" 2 "$(turn alice travel days 'Plan the days' | grep -o '"code":"invalid_day"' | grep -c .)"
   want "days are 1, 3 and 4" '["## Day 1","## Day 3","## Day 4"]' "$(state_of alice travel days '.state.itinerary | [scan("## Day [0-9]+")]')"
   ```

## Gotchas

- Travel uses Chat Completions, the other agents use Responses. A provider change needs both.
- A tool result that says `ok` proves little. The state request proves that it was saved.
