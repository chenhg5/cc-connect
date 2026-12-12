# Platform-Native Cards

Scripts and agents can send a card authored in the platform's own format
(currently Feishu/Lark card JSON) and later replace it in place, for example
to turn a "running" status card into a "done" card.

```bash
# Send: prints the card's message id
id=$(cc-connect send --card /tmp/build-card.json --uuid build-1234)

# Replace the same card later through the local API
curl --unix-socket ~/.cc-connect/run/api.sock -X POST http://unix/cards/update \
  -H 'Content-Type: application/json' \
  -d "{\"message_id\":\"$id\",\"card\":$(cat /tmp/build-done-card.json)}"
```

- `POST /send` accepts `card` (a JSON object of at most 1 MiB) instead of
  `message`; a card is sent unchanged and cannot be combined with `message`,
  `tts_text` or attachments, nor with `at_users` / `at_all` (put mentions
  inside the card), nor with `work_dir` / `cwd` (a card is posted into the
  session's chat and does not start or bind an agent session).
- A successful card send answers `200` with one of two statuses:
  - `{"status":"ok","message_id":"..."}`: the card was sent; `cc-connect
    send --card` prints the id.
  - `{"status":"sent_without_id","message_id":""}`: the platform accepted the
    card but reported no message id, so it cannot be updated later.
    `cc-connect send --card` prints nothing to stdout, warns on stderr and
    exits 0: the card was sent, so do not retry it.

  Any other response without an id makes `cc-connect send --card` exit
  non-zero.
- `uuid` (with `card` only, at most 50 characters) is passed to the platform
  as its deduplication key. Deduplication is the platform's, not
  cc-connect's: every request is forwarded, including concurrent retries,
  and Feishu posts at most one message per uuid within its window of about an
  hour (after that, the same uuid sends another card). Feishu does not
  compare content: a reused uuid with a new card is answered as a success
  while the chat keeps the first card, so **use a new uuid whenever the card
  or the target changes**. To catch that mistake, cc-connect binds each uuid
  to the session and card (ignoring whitespace) it was first sent with for
  one hour and answers `409 Conflict` to a send that reuses it for anything
  else, even if the first send failed at the platform (a send that stops
  before reaching the platform, for example while cc-connect shuts down,
  leaves the uuid free). This check is per project, kept in memory and lost
  on restart.
- `POST /cards/update` takes `message_id` and `card`, plus optional `project`
  and `session_key` (needed only when a project has several card-capable
  platforms; the platform is resolved from it the same way `/send` does,
  workspace-prefixed keys included). It has the same 1 MiB card limit
  (`413` above it) and outgoing rate limit as `/send`.
- `/cards/update` does not check that `message_id` belongs to the session or
  project it names: `session_key` only selects the platform, and the id is
  patched on that platform. The trust boundary is the same as for `/send`,
  the local API socket that only its owner can access (mode 0600).
- Platforms that cannot send or update raw cards answer `501 Not Implemented`.
