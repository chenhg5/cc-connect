# Progress-card occurrence times

Progress cards show `HH:mm:ss ·` before rows with a recorded occurrence time.
These times are displayed by:

- Feishu rich and structured cards (`progress_style = "card"`);
- Discord structured cards (`progress_style = "card"`);
- the card-style Markdown fallback, which a [bridge](bridge-protocol.md)
  adapter receives when its progress style resolves to `card` (via
  `progress_style` metadata, or the `card`, `preview` and `update_message`
  capabilities) without structured-payload support.

Compact and legacy progress do not show times. Telegram normalises
`progress_style = "card"` to `compact`, so it shows none. Legacy rows without a
timestamp keep their previous appearance.

Each timestamp records when the cc-connect process first observes that row:

- A rich-card tool row is updated in place when its result arrives, retaining the
  tool's start time.
- A rich-card `TodoWrite` row is replaced by the turn's next `TodoWrite` call, so
  it shows the current checklist and the time of that latest call.
- A structured card appends separate tool-use and tool-result rows. The use row
  shows its start time; the result row shows when the result arrived. For example,
  a tool starting at `14:03:07` and completing thirty seconds later shows
  `14:03:07 ·` on the use row and `14:03:37 ·` on its result row.

Refreshes, truncation, and finalization do not restamp existing rows. Times use
the originating process's local timezone; structured payloads preserve its UTC
offset. No new configuration is required.
