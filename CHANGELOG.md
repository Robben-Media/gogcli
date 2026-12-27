# Changelog

## Unreleased

Current capabilities of the native Google MCP server (`gog-mcp`). This section describes the tree as it stands; there is no versioned release for these notes yet.

### Server

- Native Go MCP server (`gog-mcp`) speaking MCP over stdio by default, with optional stateless Streamable HTTP (`--http-addr` + authenticated caller file, endpoint `/mcp`).
- Explicit account model: `accounts_list` reports connected Google accounts with per-account capabilities; every Google operation takes an explicit `account_id`. No ambient default account.
- Startup grant model: operation allow-lists (`--allow-operations` / `--grants-file`), account/client/action grants, and config policies. stdio reloads grants and policies on SIGHUP; HTTP callers are a validated startup snapshot.
- Bounded execution: per-request Google API attempt budget (1–256, default 32, including retries), per-tool deadline (default 30s), server-wide concurrency limit (default 32), and 8 MiB body bounds. Truncated responses say so.

### Tools and discovery

- `mail_compose_send` and `mail_draft_send` check outside recipients for same-subject Sent mail at any age and any mail within 48 hours. Replies skip participants on the newest non-draft message when it came from outside. Complete searches identify unread and unreadable candidates. After review, `sent_approval` requires `message_ids` and a one-line `reason` for a distinct email. The `approval_ref` is optional. Receipts return the full reason. Logs record only validated review IDs, their count and whether a reason was given. The any-age search quotes letters-only words separately and falls back to recipient history for nonempty subjects without one. It compares the full decoded subject.

- Curated read-only operations for Gmail (search, message, thread), Drive (search, metadata), Google Docs (bounded text extraction), Calendar (lists, events, free/busy), GA4 (properties, metadata, reports), Search Console (sites, queries), and Sheets (metadata, range reads). All are `SafeRead`.
- `tagmanager_publish_version` publishes one exact, reviewed Tag Manager version and names the version it replaced. It refuses when another version than the expected one is live. It needs its own grant and the `tagmanager.publish` scope. Refs #274.
- Compact discovery (`--discovery=compact`): `capabilities_search`, `capabilities_describe`, and `capabilities_execute` gateways, so clients discover granted operations on demand.
- Extended API catalog (`--api-catalog`, requires compact discovery): 1,108 pinned Google discovery methods across 29 services executed as JSON REST, plus Business Profile account/location list reads and an exact `businessprofile_get_location` read. Business Profile has no write operation; `businessprofile.ForbiddenUpdateMask` rejects update masks that touch the business name, address or phone numbers, wildcards and empty masks, and any future write must call it. Catalog access follows the same grants as everything else; media upload/download transports are excluded.
- Guided authoring workflows: formatted mail prepare/draft/send, and structured creation for Docs, Slides, and Sheets, each with explicit call caps.
- `mail_draft_review` and `mail_draft_send` send an existing Gmail draft unchanged. The send needs the content digest from the review and refuses a draft that changed since (`precondition_failed`). It also needs the ID of the approval, which it returns with the result. It delivers the exact message it checked, so a later edit cannot go out. The review shows all headers, text parts and attachments, or refuses. Each has its own grant, which no older pattern covers. Refs #273.
- Five read-only workflow recipe resources (`gog://workflows/v1/{mail,documents,calendar,reporting,sheets}`). Resources, not native MCP Skills.

### Media

- Bounded Gmail attachment reads and Drive download/export operations returning temporary account-bound artifact references (`gog://media/{id}`) that expire after 15 minutes, with optional inline delivery capped at 1 MiB default / 2 MiB maximum.
- Bounded Drive content writes (`drive_create_file`, `drive_update_file`) including optimistic `expected_version` replacement.

### Accounts and safety

- Browser OAuth onboarding through the loopback account connect page (`--connect-addr`): connect, reconnect, disconnect, and status, using the app-owned OAuth client bucket. No service account keys.
- Writes disabled by default; enabled only with `--enable-writes` plus explicit write grants. Ambiguous writes surface `outcome_unknown` and must be reconciled before repeating.
- Tokens stored in the OS keyring or encrypted keyring file; HTTP callers authenticate with SHA-256 token digests. Credentials, tokens, and registries stay outside Git.

### Deployment

- Container package in `deploy/google-mcp/` (Dockerfile, Compose, smoke test) for a single Google MCP service behind an existing ingress; see `deploy/google-mcp/README.md`.

### Fixes

- Mail compose `plain_with_html_alternative` with an included signature now puts the sanitized HTML signature (images, links, styles) in the HTML part instead of HTML generated from the plain-text signature, which showed `[Image: …]` placeholders. The plain part is unchanged. Refs Fleet #410.
- Mail compose now encodes every chunk of a non-ASCII Subject as an RFC 2047 encoded-word and folds Subject lines at 76 bytes. An ASCII chunk used to stay plain text, so decoders kept the folding space and showed `charge d` for `charged`. ASCII-only subjects are unchanged. Refs Fleet #805.
- A safe read whose Google response headers do not arrive within two fifths of the time left on the per-tool deadline (at most 12s of the default 30s) is abandoned and replayed once on a new connection that is closed after the replay; the replay runs to the deadline. When too little time is left for a replay, the single attempt runs to the deadline. GA4 reports that Google left unanswered on a pooled HTTP/2 stream used to spend the whole deadline on one attempt. Writes are never bounded or replayed. Pooled Google connections now send an HTTP/2 PING after 10s without a frame and close if it is not answered within 5s. Refs Fleet #906.
- The Streamable HTTP server keeps its request context and connection read/write deadlines 10s past the per-tool deadline, so a `deadline_exceeded` tool result reaches the client. The connection used to close at the same moment the result was ready, and the ingress returned 502 Bad Gateway. Refs Fleet #906.
- Deleting an Analytics key event now reads the event first and returns it in full, instead of an empty object. If the read fails, nothing is deleted; if the outcome of the delete is unclear, the error contains the event. Refs #271.
