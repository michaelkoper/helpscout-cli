# CLAUDE.md

Internal Go CLI wrapping the [Help Scout Inbox API 2.0](https://developer.helpscout.com/mailbox-api/) (`https://api.helpscout.net/v2`). Used to fetch the latest support tickets from the Nusii Help Scout account.

## Build & run

```bash
go build -o helpscout .
./helpscout <command>
```

## Auth

OAuth2 **client credentials** flow (internal app, no user consent step). Two env vars, stored in `.env` (gitignored):

- `HELPSCOUT_APP_ID` — from Help Scout: Your Profile → My Apps → Create My App
- `HELPSCOUT_APP_SECRET` — same app

`godotenv` loads `.env` automatically. `.env.example` is the template. Never commit `.env` or print tokens.

Access tokens last 2 days and Help Scout asks that you only mint a new one after expiry, so the token is cached at `os.UserCacheDir()/helpscout-cli/token.json` (0600). A 401 on a cached token clears the cache and retries once with a fresh token.

## Supported commands

- `mailboxes` — GET `/v2/mailboxes`, table of id/name/email (needed to find `--mailbox` IDs)
- `latest [--mailbox --status --limit --json]` — GET `/v2/conversations` sorted `createdAt desc`, default `--status=all --limit=10`
- `conversations [...latest flags, --tag --assigned-to --modified-since --query --sort --order]` — full filter passthrough
- `show <id> [--json]` — GET `/v2/conversations/{id}?embed=threads`; renders threads as plain text (HTML stripped), oldest first
- `close <id> [--status=closed]` — PATCH `/v2/conversations/{id}` with a JSON Patch `replace /status` op; `--status=active` reopens
- `source <id> [thread-id]` — GET `/v2/conversations/{id}/threads/{threadId}/original-source`, prints the `original` RFC 822 text (headers + MIME). Without a thread id it takes the oldest `customer` thread. Read-only; used by the nusii-landing `helpscout-sweep` skill for Authentication-Results, Reply-To and List-Unsubscribe
- `create --mailbox --to --subject --body-file [--first-name --last-name]` — POST `/v2/conversations` (type `email`) with one `reply` thread marked `draft: true`, so nothing is emailed until someone clicks Send in Help Scout. Prints the id and `Web-Location` from the 201 headers (`requestWithHeader`). Body is HTML; `--body-file=-` reads stdin. Draft-only on purpose: no flag to send directly

`latest`/`conversations` paginate server pages until `--limit` rows are collected. `--json` prints the raw conversation objects (a JSON array), so nothing is lost versus the API response.

## Known gaps

- **Nearly read-only.** `close` (status change) and `create` (draft conversation) are the only writes; there are no reply/note endpoints on existing conversations. Write requests count double against the rate limit — think twice before adding more writes.
- **No 429 backoff.** The API returns `X-RateLimit-Retry-After` on throttle; the CLI just surfaces the error. Interactive use won't hit limits (they're hundreds of requests/minute per account).
- **`show` takes the conversation `id`, not the ticket `number`.** The `id` is the first column's source (`latest --json` shows both). Lookup by number: `conversations` + API's `number` param isn't wired to a flag yet.
- **HTML stripping is regex-based** — good enough for email bodies, not a real HTML parser. `--json` has the original markup.

## Architecture

Single `main.go`, stdlib + `godotenv` only (same style as the Fathom and GSC CLI siblings). Subcommand dispatch via `os.Args[1]` + per-command `flag.NewFlagSet`; commands with a positional id parse through `parseInterspersed`, so flags work before or after the id (plain `fs.Parse` stops at the first positional and silently drops `close 123 --status=active`'s flag); `newListFlags` shares `--mailbox/--status/--limit/--json` between `latest` and `conversations`. Responses are HAL JSON — conversations are kept as `json.RawMessage` and only the table columns are typed. Keep it flat — no cobra/viper.

`main_test.go` covers token caching, the 401 retry, pagination, and rendering via `httptest` — `apiBase`/`tokenURL`/`cacheDir` are vars so tests can point them at the fake server.

## Siblings

`~/code/cli/fathom/` (Fathom Analytics) and `~/code/cli/gsc/` (Google Search Console) are the same shape and style. Keep structural changes in sync across the three.
