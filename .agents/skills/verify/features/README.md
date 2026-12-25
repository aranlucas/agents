# Agents gateway features

| File | Covers |
| --- | --- |
| [conversations.md](conversations.md) | Sign-in, one agent turn, saved state, bad tool arguments, provider failure |
| [threads.md](threads.md) | List, reopen, stop and delete threads, and a restart |
| [grocery.md](grocery.md) | Draft lists, and saves through the shopper's grocery account |
| [memory.md](memory.md) | Facts that one agent saves and every agent sees |
| [startup.md](startup.md) | The real binary: configuration checks and migrations |

## Preconditions for every file

Launch, Doctor and Helpers from [SKILL.md](../SKILL.md) ran in this shell, and Doctor printed all five lines. Each file uses its own threads, so the order does not matter. To repeat a file, clean up and launch again.

## Proof rules

- A `want` line prints what the app answered. Quote it. Any `FAILED` line is a finding.
- Check the saved state or the request that was sent, not only the reply: the scripted model says "saved" whatever happened.
- The real provider limits apply: about 50 model requests in one minute, then `provider_rate_limit`. Wait a minute and repeat the step.
- Never script `load_web_page` with a public address: that tool reads the real internet.
