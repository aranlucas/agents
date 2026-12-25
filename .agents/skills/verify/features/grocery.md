# Grocery lists

The grocery agent drafts a shopping list in the thread. Saving goes to the shopper's own grocery account, with the shopper's own token.

## Sub-features

- Draft a list, mark it ready and change it.
- Save through the grocery server when the shopper is connected.
- Without a connection, or with another person's token, nothing is sent.

## How to get to it (user POV)

Ask the grocery agent for a list, connect the grocery account, and press Save.

## Driving it with curl

Preconditions: [the common ones](README.md#preconditions-for-every-file). The grocery server is a fake that speaks MCP and writes each call to `$RUN/state/grocery.jsonl`.

1. Draft a list and mark it ready. An empty thread cannot be marked ready.

   ```sh
   script_model '{"calls":[{"name":"mark_list_ready","arguments":{"summary":"x"}}],"text":"No."}'
   want "empty list refused" '"code":"shopping_list_required"' "$(turn alice grocery empty 'Ready?' | grep -o '"code":"[a-z_]*"')"
   script_model '{"calls":[{"name":"set_shopping_list","arguments":{"title":"Weekly","items":["2x milk","eggs"]}},{"name":"mark_list_ready","arguments":{"summary":"Two items"}}],"text":"Ready."}'
   turn alice grocery list 'Milk and eggs please'
   want "draft" '["Weekly",["2x milk","eggs"],"ready",false]' "$(state_of alice grocery list '.state | [.list_title, .shopping_list, .status, .kroger_connected]')"
   ```

2. Try to save while not connected. The agent has no such tool, and the grocery server gets nothing.

   ```sh
   saves() { grep -c '"tool":"create_shopping_list"' "$RUN/state/grocery.jsonl" 2> /dev/null; }
   script_model '{"calls":[{"name":"create_shopping_list","arguments":{"name":"Weekly","items":[{"productName":"Milk","quantity":2}]}}],"text":"Done."}'
   want "no tool without a connection" 1 "$(turn alice grocery list 'Save it' | grep -c 'no tool with that name is available')"
   want "grocery server got no save" 0 "$(gate && touch "$RUN/state/grocery.jsonl" && saves)"
   ```

3. Send bob's grocery token with alice's sign-in. The run is refused before it starts.

   ```sh
   want "another person's token" '{"error":"invalid_kroger_token"} | 401' "$(turn alice grocery list 'Save it' -H "X-Kroger-Access-Token: $(cat "$RUN/state/bob-kroger.token")")"
   want "still no save" 0 "$(saves)"
   ```

4. Connect and save. The call arrives once with the exact items.

   ```sh
   turn alice grocery list 'Save it' -H "X-Kroger-Access-Token: $(cat "$RUN/state/alice-kroger.token")"
   want "one save with the items" '{"items":[{"productName":"Milk","quantity":2}],"name":"Weekly"}' "$(jq -cS 'select(.tool == "create_shopping_list") | .arguments' "$RUN/state/grocery.jsonl")"
   want "pantry reached the state" '[true,"Rice"]' "$(state_of alice grocery list '.state | [.kroger_connected, .shopping_profile.pantry[0].name]')"
   ```

5. Change the ready list. It is a draft again, and a blank item changes nothing.

   ```sh
   script_model '{"calls":[{"name":"set_shopping_list","arguments":{"title":"Weekly","items":["eggs"]}},{"name":"set_shopping_list","arguments":{"title":"Blank","items":["tea"," "]}}],"text":"Changed."}'
   want "blank item refused" '"code":"invalid_list_item"' "$(turn alice grocery list 'Only eggs' | grep -o '"code":"[a-z_]*"')"
   want "draft again" '["Weekly",["eggs"],"planning"]' "$(state_of alice grocery list '.state | [.list_title, .shopping_list, .status]')"
   ```

## Gotchas

- The fake accepts every save. It proves what the gateway sends, not what the real server does with it.
- `$RUN/state/*.token` are signed by this run and work nowhere else.
