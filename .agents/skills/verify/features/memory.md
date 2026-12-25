# Shared memory

A person tells one agent a fact about themselves. Every agent of that person sees it, until it is forgotten.

## Sub-features

- Save a fact, only with the person's own words as proof.
- Other agents get the fact with each model request. Other people never do.
- List and forget facts from any agent.

## How to get to it (user POV)

Tell any agent "Remember that I am allergic to kiwi", then talk to another agent.

## Driving it with curl

Preconditions: [the common ones](README.md#preconditions-for-every-file).

1. Save a fact through the travel agent, then try one the person never said.

   ```sh
   script_model '{"calls":[{"name":"remember_fact","arguments":{"fact":"Allergic to kiwi.","quote":"I am allergic to kiwi"}}],"text":"Noted."}'
   want "fact saved" 1 "$(turn alice travel fact 'Remember that I am allergic to kiwi!' | grep -c '"fact":"Allergic to kiwi.".*"saved_by":"travel"')"
   script_model '{"calls":[{"name":"remember_fact","arguments":{"fact":"Is a vegan.","quote":"I am a vegan"}}],"text":"Hm."}'
   want "unsaid fact refused" 1 "$(turn alice travel fact 'What is the weather?' | grep -c '"code":"not_stated"')"
   ```

2. Talk to the fitness agent as alice and as bob. Read what the model received.

   ```sh
   script_model '{"text":"Hi."}'
   last_request() { tail -1 "$RUN/state/model.jsonl"; }
   turn alice fitness other 'Hello'
   want "alice's fact reached the other agent" '1 0' "$(last_request | grep -c 'Allergic to kiwi') $(last_request | grep -c 'Is a vegan')"
   turn bob fitness other 'Hello'
   want "bob's request has no fact" 0 "$(last_request | grep -c 'Allergic to kiwi')"
   ```

3. Bob tries to forget alice's fact, then alice does it from another agent.

   ```sh
   script_model '{"calls":[{"name":"forget_facts","arguments":{"ids":[1]}}],"text":"Ok."}'
   want "bob cannot forget it" 1 "$(turn bob grocery forget 'Forget it' | grep -c '"code":"fact_not_found"')"
   want "alice forgets it" 1 "$(turn alice grocery forget 'Forget the allergy' | grep -c '"forgotten":\[{"fact":"Allergic to kiwi."')"
   script_model '{"calls":[{"name":"list_facts","arguments":{}}],"text":"None."}'
   want "nothing is left" 1 "$(turn alice wellness forget 'What do you know?' | grep -c 'TOOL_CALL_RESULT {"facts":\[\],"ok":true}')"
   ```

## Gotchas

- Use a fact that the code does not mention. "Allergic to shellfish." is an example in the tool's own description, so every model request contains it.
- The first fact in a new database has id 1. In a run that already saved facts, read the id from step 1.
- A quote must be in the person's own message. Text of the agent or of a web page does not count.
