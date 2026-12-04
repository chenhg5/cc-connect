# Community Tools

This page lists community-maintained tools and helpers built around cc-connect.

These tools are not official cc-connect components unless explicitly stated. Please report issues, feature requests, and support questions to each tool's own repository.

## CC-Tray

A lightweight Windows tray controller for an already configured `cc-connect daemon` running inside WSL.

- Repository: https://github.com/STAR-REIN/CC-Tray
- Platform: Windows + WSL
- Package: single native exe, about 260 KiB
- Features:
  - daemon status/start/restart/stop
  - WSL distribution/user detection
  - optional keep-running mode
  - optional Windows startup
  - optional stop-on-exit
  - EN/ZH/KO/JA/FR menu language support
- Maintainer: [STAR-REIN](https://github.com/STAR-REIN)
## deja-vu

Local session memory, BM25 transcript search, and cross-agent handoff for Claude Code, Codex, Cursor, Gemini CLI, and other agents bridged by `cc-connect`.

- Repository: https://github.com/vshulcz/deja-vu
- Platform: macOS, Linux, Windows
- Package: single Go binary via Homebrew (`brew install vshulcz/tap/deja`), npm (`@vshulcz/deja-vu`), or GitHub Releases
- Features:
  - full-text BM25 search across local transcripts from 53 coding agents
  - MCP server and lifecycle hooks for session-start recall and compaction survival
  - structured `deja handoff` continuation briefs between agents
  - local-only SQLite index with pattern secret redaction
- Maintainer: [vshulcz](https://github.com/vshulcz)
