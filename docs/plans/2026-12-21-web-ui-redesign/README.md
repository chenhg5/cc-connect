# Web UI redesign: audit and proposal

Status: waiting for approval. Nothing in `web/` has changed yet.

All screenshots use the real binary built from `main` with invented demo data, at 1440 px and 390 px wide. `current/` has every page in both themes; `proposed/` has the mockups; `mockups/` has their HTML (add `?theme=dark`).

## How the web UI works today

- **Source:** `web/`, React 19, TypeScript, Vite and Tailwind 3. Seven languages, light, dark and system themes.
- **Serving:** `web/embed.go` embeds `web/dist` in the Go binary, and the management server serves it (port 9820 by default). `web/dist` is not committed; `make build` and CI build it. The `no_web` tag leaves it out.
- **CI:** builds the UI, rejects `console` and `debugger` statements, and runs `pnpm test`. The tests cover the layout, locale keys and three small helpers. No test covers a page.

## Audit

### Bugs found while using it

Each was reproduced in a browser.

| # | Problem | Effect |
|---|---|---|
| 1 | The Copy button on highlighted code blocks copies an empty string | Copy silently fails and clears the clipboard |
| 2 | Opening chat in a second tab disconnects the first. The server keeps one connection per adapter name, and every tab registers as `web` | Both tabs keep reconnecting and show "disconnected" |
| 3 | Enter sends the message while a Chinese, Japanese or Korean input method is still composing | Half-typed messages are sent |
| 4 | If settings fail to load, the System page shows defaults with no error, and Save sends those defaults | Real settings can be overwritten |
| 5 | If projects fail to load, the page says "No projects configured" | An outage looks like missing data |
| 6 | Login shows "Invalid or expired token" for every failure, including a server that can't be reached | People look for the wrong problem |
| 7 | The Add job dialog is taller than a phone screen (tested at 390 × 664) and doesn't scroll | Its title, Close and Save buttons are out of reach |
| 8 | Cron schedules are always labelled in Chinese | Unreadable in the other languages |
| 9 | Code blocks are labelled "HLJS LANGUAGE-GO", and inline code shows its backticks | Looks broken |
| 10 | An unknown address shows a blank page | No way back |

Found by reading the code: the login field "Server URL" is saved but never used, and the header Refresh button does nothing on Providers, Skills or an open chat.

### Look and layout

- **Everything is a card.** Projects, sessions, jobs and providers are all small boxes in a grid, so names get cut off and rows can't be compared.
- **The dashboard doesn't answer "is it working?"** The largest text is the version number. A failed job isn't mentioned.
- **Projects and Chat look the same.** Both show one card per project. Reaching a particular chat takes a project card, then a hidden drawer.
- **Too many styles.** There are 10 text sizes (down to 9 px), 7 corner radii and three different toggles. Tabs come in two styles.
- **Green means too much:** brand, buttons, selected items, agent names, tags and "connected". In dark mode it glows against near-black.
- **Gradients and blur** add noise and make the panel edges hard to see.

![Current dashboard](current/dashboard-desktop-light.webp)

### Mobile

- Project tabs run off the screen, chat tables are clipped, and the Providers heading is squeezed beside its buttons.
- Skills keeps two columns, leaving about 140 px for the content.
- Edit, delete, run and copy buttons appear only on hover, so touch users may never see them.

### Loading, empty and error states

- Most pages load with grey "Loading..." text, untranslated.
- Empty pages show an icon and a sentence but no button for the next step.
- Errors and confirmations use browser `alert` and `confirm` boxes in 12 places. Several failures show nothing.

### Accessibility

- White on the light theme's green button has 3.3:1 contrast, and the light grey text 2.5:1. The minimum is 4.5:1.
- Dialogs aren't announced as dialogs, don't take focus and don't close with Escape.
- Cron cards can't be opened from the keyboard.
- Several icon buttons have no name, and the System page has 9 fields without a linked label.

## Direction

**A quiet control panel.** Flat neutral surfaces, readable lists, and one green used only for the main action, the current item and "working". Red appears only when something needs attention.

### Colour

| Token | Light | Dark | Use |
|---|---|---|---|
| canvas | `#f5f6f5` | `#0f1211` | page |
| surface | `#ffffff` | `#161a18` | lists, forms, conversation |
| sunken | `#eceeec` | `#202622` | selected item, inline code |
| line | `#dfe3e0` | `#2b322e` | borders |
| text | `#18211c` | `#e7ece9` | main text |
| muted | `#535e57` | `#a8b2ac` | supporting text |
| subtle | `#606a64` | `#8c968f` | times, hints |
| accent | `#0f7a3d` | `#4ade80` | main action, links, active state |
| accent-soft | `#e2f2e7` | `#17301f` | your own chat messages |
| danger | `#b42318` | `#ff9b8f` | failures, destructive actions |

All text in the mockups measures at least 4.5:1 in both themes.

### Type, spacing and shape

- System fonts, including the Chinese and Japanese ones. No font downloads, so it works offline.
- Five sizes: 22 page title, 15 section title and chat text, 14 body, 13 supporting, 12 smallest. Weight and colour do the rest.
- 4 px spacing grid. 6 px corners on controls, 10 px on panels. Shadows only on things that float.
- Touch targets are 44 px on phones, except where a control sits inside a list row (40 px).

### Shared components

Button, icon button, field, select, switch, tabs, list row, status, dialog, confirm dialog, toast, page header, and loading, empty and error states. Each replaces the copies now spread across pages.

## Before and after

### Dashboard

The status line says whether it's running, failures come first, and recent sessions are readable.

| Before | After |
|---|---|
| ![](current/dashboard-desktop-light.webp) | ![](proposed/dashboard-desktop-light.webp) |
| ![](current/dashboard-desktop-dark.webp) | ![](proposed/dashboard-desktop-dark.webp) |

### Chat

Sessions from every project sit beside the conversation. The agent's replies use the full reading width, code has a working Copy button, and the message box grows with the text.

| Before | After |
|---|---|
| ![](current/chat-view-desktop-light.webp) | ![](proposed/chat-desktop-light.webp) |
| ![](current/chat-view-desktop-dark.webp) | ![](proposed/chat-desktop-dark.webp) |

### Cron

One row per job: on or off, schedule in words, last result, and Run now always visible. The error appears under the job that failed.

| Before | After |
|---|---|
| ![](current/cron-desktop-light.webp) | ![](proposed/cron-desktop-light.webp) |
| ![](current/cron-desktop-dark.webp) | ![](proposed/cron-desktop-dark.webp) |

### System

Label and explanation on the left, control on the right. Unsaved changes stay in view with Save and Discard.

| Before | After |
|---|---|
| ![](current/system-desktop-light.webp) | ![](proposed/system-desktop-light.webp) |
| ![](current/system-desktop-dark.webp) | ![](proposed/system-desktop-dark.webp) |

### Mobile, before then after

| Dashboard | Chat | Cron | System |
|---|---|---|---|
| ![](current/dashboard-mobile-light.webp) | ![](current/chat-view-mobile-light.webp) | ![](current/cron-mobile-light.webp) | ![](current/system-mobile-light.webp) |
| ![](proposed/dashboard-mobile-light.webp) | ![](proposed/chat-mobile-light.webp) | ![](proposed/cron-mobile-light.webp) | ![](proposed/system-mobile-light.webp) |

## Plan

Each PR can be reviewed and released alone, uses only the existing APIs, updates all seven languages, adds tests, and includes before and after screenshots.

1. **Bug fixes, no redesign:** items 1, 3 to 6 and 8 to 10.
2. **Foundations:** colour tokens, type, shared controls and focus styles. Restyles every page without moving anything.
3. **Dialogs and feedback:** accessible dialogs that scroll (item 7), confirm dialogs and toasts instead of browser boxes, shared loading, empty and error states.
4. **Navigation shell:** grouped sidebar, no desktop top bar, page headers, mobile bar.
5. **Dashboard.**
6. **Cron:** list and form.
7. **Chat, conversation:** messages, code blocks, tables and message box.
8. **Chat, session list:** sessions beside the conversation. Existing `/chat/:name?session=` links keep working.
9. **System:** new form layout, unsaved changes, config file tab.
10. **Projects:** list, detail tabs and the add-project steps.
11. **Providers, Skills and Login.**
12. **Clean-up:** remove the unused Sessions and Bridge pages and `preview.html`.

## Decisions for the maintainer

1. **Default theme.** It is dark today. I suggest following the device setting for new visitors; saved choices stay.
2. **"Server URL" on login.** It has no effect. I suggest removing it.

## Outside the UI

Not part of this plan; reported for a separate decision.

- **Item 2, two chat tabs.** The bridge keeps one connection per adapter name (`core/bridge.go`), so a proper fix probably needs a server change.
- **Failed platforms look connected.** A QQ platform that failed to start was still reported as `connected: true`. The API assumes "connected" unless the platform reports its own health (`core/management.go`).
- **List order changes.** `/skills` returns projects in random order, and the dashboard's project order also changed between loads. The UI can sort them.
- **Secrets are sent to the browser.** `/config` and `/providers` return API keys and tokens in full to a logged-in user, and System shows them under Raw config. The new config tab can hide them on screen, but they would still be sent.
