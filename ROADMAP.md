# Roadmap

Features for the mobile apps, in order. Each line says what you can do once it ships.

## Now

- **Delete a conversation:** remove a thread from the app, along with its saved state, artifacts and pending tool calls. The gateway side is done (`DELETE /threads/{threadId}` with `agentId` in the JSON body); the apps still need a list and a delete button.
- **See what the agents remember:** review and remove saved facts on a settings screen. All four agents already share facts and can list or forget them in chat; the apps need the screen, and the gateway a way to serve it.

## Next

- **Pick up a finished run:** close the app during a long reply, then get a push notification when the answer is ready.
- **Usage per reply:** see which model answered and how many tokens it used.
- **Rename a conversation:** give a thread a title you choose so it is easy to find later.

## Later

- **Past orders:** ask what was in a recent order. The grocery account records orders but has no tool that lists them.
- **Photo input:** photograph a fridge, pantry or receipt to update a grocery list or shopping profile.
- **Shared trips:** plan a trip with household members, as you already can with saved grocery lists.
