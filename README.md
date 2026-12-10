# helpscout

A small Go CLI for pulling support tickets out of [Help Scout](https://www.helpscout.com) via the [Inbox (Mailbox) API 2.0](https://developer.helpscout.com/mailbox-api/). Built to answer "what are the latest support tickets?" from the terminal (or from an AI agent).

> **Why a CLI and not an MCP server?** Help Scout does not offer an official MCP server (checked July 2026 — [developer.helpscout.com](https://developer.helpscout.com/) lists Apps, Beacon, Inbox API, Docs API, and Webhooks only). Community MCP servers exist (e.g. [drewburchfield/help-scout-mcp-server](https://github.com/drewburchfield/help-scout-mcp-server)), but they're third-party code with full access to customer support data. This CLI talks to the API directly with our own credentials instead.

## Setup

1. In Help Scout, go to **Your Profile → My Apps → Create My App**. Give it a name; the redirection URL is only used by the authorization-code flow, so anything (e.g. `http://localhost`) works — this CLI uses the client-credentials flow.
2. Copy the App ID and App Secret into `.env`:

```bash
cp .env.example .env
# then edit .env
```

3. Build:

```bash
go build -o helpscout .
```

## Usage

```bash
./helpscout mailboxes                         # list inbox IDs
./helpscout latest                            # 10 newest tickets across all inboxes
./helpscout latest --mailbox=123 --limit=25   # newest 25 in one inbox
./helpscout latest --status=active            # only active tickets
./helpscout show 2513                         # read one ticket with its threads
./helpscout show 2513 --json                  # raw JSON, threads embedded
./helpscout close 2513                        # close a ticket
./helpscout close 2513 --status=active        # ...or reopen it
./helpscout source 2513                       # original email: headers (SPF/DKIM/DMARC, List-Unsubscribe) + MIME
./helpscout create --mailbox=123 --to=jane@example.com --subject="Hello" --body-file=reply.html
                                              # new conversation with a DRAFT reply (not sent)

# full filter set
./helpscout conversations --tag=bug --order=asc --modified-since=2026-07-01T00:00:00Z
./helpscout conversations --query='(subject:"refund")' --json
```

`latest` and `conversations` print a table (number, status, created, customer, subject); add `--json` for the raw conversation objects. `show` renders the full thread history as plain text.

## Auth details

Uses the OAuth2 **client credentials** flow: `POST https://api.helpscout.net/v2/oauth2/token` with the App ID/Secret, giving a bearer token valid for 2 days. The token is cached in `~/Library/Caches/helpscout-cli/token.json` (or `$XDG_CACHE_HOME/helpscout-cli` on Linux) and only re-minted after it expires, per Help Scout's guidance. A revoked token triggers one automatic re-auth and retry.

## Rate limits

Limits are per account and plan-dependent; the API returns `429` with `X-RateLimit-Retry-After` when throttled. Reads count as 1 request, writes as 2 (`close` and `create` are the only writes this CLI does).

## Tests

```bash
go test ./...
```

Tests run against a local `httptest` server — no credentials or network needed.
