# Shared outbound message contracts

`Cases()` supplies the same user-authored content to the Weixin, Telegram and
DingTalk adapter tests. Expected fragments and link destinations are written
independently of the renderers. They cover Unicode, paragraph order, headings,
emphasis, lists/quotes, links, inline/fenced code and tables.
Code cases include `a*b*c`, Python `*args`/`**kwargs`, and `python3`/`c++`
fence metadata. Telegram's HTML fallback also compares decoded code regions
exactly, rejecting stray language-name characters inside those code regions.

The adapters execute their public `Reply` and `Send` methods. Local HTTP servers
inspect the real wire envelope and routing fields. Telegram uses the real bot SDK
and also exercises native-rich rejection, HTML fallback and HTML rejection to
plain text. Native Telegram requests are explicitly rerouted to the local server;
none of these tests use bot credentials or send to a live service.

These tests guarantee content preservation and routing, not visual parity.
Weixin currently sends raw Markdown: its preservation contract intentionally
neither requires raw Markdown nor declares it an acceptable final presentation.
The independent normalization fix (#2217) must also preserve the literal code
operators/Markdown-looking text in these cases. After that fix is reviewed, add
its plain-text presentation contract without weakening content preservation.

Remaining contracts include long-message chunk boundaries, structured
`core.Card` actions/callback targets and platform-specific visual acceptance.
A green local payload contract is not evidence that a phone displayed a message
or that a production API accepted it.
