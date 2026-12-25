# Startup

The deployed binary checks its configuration before it opens a port, and migrates its database.

## Sub-features

- Production refuses a changed model address, sign-in address or missing setting.
- `migrate` builds the schema, and can run again.

## How to get to it (user POV)

Deploy the gateway, or run `agents` and `agents migrate`.

## Driving it with the binary

Preconditions: [the common ones](README.md#preconditions-for-every-file). Launch built `$RUN/agents` from the same copy.

1. Start it with settings that production must refuse. Each prints the reason and exits 1.

   ```sh
   binary() { gate || return 1; (cd "$RUN/state" && env -i HOME="$RUN/home" "$@" 2>&1; echo "exit $?") | jq -Rr 'fromjson? .error // .' | paste -sd' ' -; }
   want "model address in production" 'load configuration: MODEL_BASE_URL is only allowed when APP_ENV is development exit 1' "$(binary APP_ENV=production MODEL_BASE_URL=http://127.0.0.1:9/v1 GROQ_API_KEY=x ZEROROUTER_API_KEY=x "$RUN/agents")"
   want "no origins in production" 'load configuration: ALLOWED_ORIGINS is required in production exit 1' "$(binary APP_ENV=production GROQ_API_KEY=x "$RUN/agents")"
   want "another sign-in address" 'load configuration: AUTH_ISSUER must match the shared auth exactly exit 1' "$(binary APP_ENV=development AUTH_ISSUER=https://auth.example/api/auth "$RUN/agents")"
   want "no environment" 'load configuration: APP_ENV is required (development, test, or production) exit 1' "$(binary "$RUN/agents")"
   ```

2. Migrate a new database twice. Every migration file is recorded once.

   ```sh
   want "migrate" 'exit 0' "$(binary APP_ENV=development DATABASE_PATH="$RUN/state/new.db" "$RUN/agents" migrate | grep -o 'exit .*')"
   want "migrate again" 'exit 0' "$(binary APP_ENV=development DATABASE_PATH="$RUN/state/new.db" "$RUN/agents" migrate | grep -o 'exit .*')"
   want "every migration applied once" "$(ls "$RUN/app/migrations/sqlite" | grep -c '\.sql$')" "$(sqlite3 "$RUN/state/new.db" 'SELECT count(*) FROM schema_migrations')"
   ```

## Gotchas

- Do not let the binary start for real: it listens on every network interface and uses the live sign-in keys. The steps above all stop before that.
