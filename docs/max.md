# MAX quick start

The MAX adapter connects an existing cc-connect project to the MAX messenger.

1. Create a bot and obtain its token in the [MAX partner portal](https://dev.max.ru/docs/chatbots/bots-coding/prepare). See the platform's requirements for account verification and bot moderation there.
2. Add this block to the cc-connect project you want to use. Replace both placeholders. Keep the token out of Git and logs; set an explicit allowlist for a personal bot.
3. Start cc-connect with that configuration, open a private chat with the bot, and send a simple test message. Verify the reply before adding more users.

```toml
[[projects.platforms]]
type = "max"

[projects.platforms.options]
token = "YOUR_MAX_BOT_TOKEN"
allow_from = "123456789" # replace with your MAX user ID
api_base = "https://platform-api2.max.ru"
```

This example uses long polling for development and testing. It does not need a public inbound URL. For production, follow the [webhook deployment guide](max-webhook.md). The [MAX API reference](https://dev.max.ru/docs-api/) documents the current API host and TLS trust requirements; do not disable certificate validation.

## Credits

The initial MAX adapter was contributed by [@alekseybv](https://github.com/alekseybv) in [#742](https://github.com/chenhg5/cc-connect/pull/742). The same contributor added fixes for Cyrillic splitting, line breaks and forwarded attachments in [#788](https://github.com/chenhg5/cc-connect/pull/788), and webhook delivery and the deployment guide in [#818](https://github.com/chenhg5/cc-connect/pull/818).
