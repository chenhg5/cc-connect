# Optional service transport authentication

Webhook and Management API clients must send credentials in an Authorization
Bearer header. Existing X-Webhook-Token and X-Bridge-Token clients remain
supported. URLs containing a `token` query parameter are rejected, including
requests that also carry a valid header. Remove the parameter from saved URLs,
proxy configuration and integrations.

Browser WebSocket clients cannot set an Authorization header. They can offer
`cc-connect` and `cc-connect-token.<base64url-encoded UTF-8 token>` subprotocols.
The server selects only `cc-connect`; it does not echo the credential. Preserve
the WebSocket protocol headers through a private reverse proxy and redact
credential-bearing headers in its logs. The bundled dashboard instead obtains
a short-lived, single-use ticket from authenticated `POST /api/v1/bridge-ticket`
so the long-lived bridge token stays server-side.

Bridge connections are bounded before registration: 16 sockets, 16 MiB frames,
64 MiB / 600 messages per minute per direction, 90-second read-idle and 30-second
write deadlines. Closing the server also closes clients awaiting registration.
Insecure development mode accepts loopback peers only, even if another handler
proxies bridge traffic. Execution and management endpoints should remain on
loopback or a controlled private network.

`cc-connect web` opens a clean login URL and displays its token separately.
Paste it into the login form; saved credential-bearing query URLs no longer
authenticate automatically and are removed from the displayed browser address.

## Migration from `?token=` URL authentication

Passing `?token=<secret>` in the URL (or embedding credentials in URL userinfo) is **removed and rejected with HTTP 401**, even if a valid header is also sent. Each server emits a one-time `WARN` log on the first rejected request. Update existing scripts, bookmarks, and integrations as follows:

- **Webhook (`/hook`)**: Remove `?token=...` from the URL and send `Authorization: Bearer <token>` or `X-Webhook-Token: <token>`.
- **Management API (`/api/v1/*`)**: Remove `?token=...` from the URL and send `Authorization: Bearer <token>`.
- **Bridge REST (`/bridge/sessions*`) & non-browser WebSocket (`/bridge/ws`)**: Remove `?token=...` from the URL and send `Authorization: Bearer <token>` or `X-Bridge-Token: <token>`.
- **Bridge browser WebSocket (`/bridge/ws`)**: Replace `?token=...` with WebSocket subprotocols `["cc-connect", "cc-connect-token.<base64url-utf8-token>"]` (unpadded base64url). The server negotiates only `cc-connect` and never echoes the credential.
- **`cc-connect web` / Dashboard login**: `cc-connect web` now opens `<base-url>/login` without `?token=...` and prints the token separately in the terminal for form entry. Saved `/login?token=...` URLs no longer auto-authenticate and strip `token` from the browser address bar.
