# Web UI redesign: audit and proposal

Status: waiting for approval. Nothing in `web/` has changed yet.

The proposal changes how the UI is organised, not only how it looks:

- **Five places instead of seven**, each with one job: Home, Chats, Schedule, Projects, Settings.
- **A project becomes one hub** for its chat apps, access, agent, jobs and skills.
- **Adding a project ends when the bot answers**, not when a form closes.
- **It lands in 14 small PRs.** The existing API and old links keep working throughout.

Three decisions are needed; they are [near the end](#decisions-for-the-maintainer).

All screenshots use the real binary built from `main` with invented demo data, at 1440 px and 390 px wide. `current/` has today's pages, `proposed/` has the mockups in both themes and sizes, and `mockups/` has their HTML (add `?theme=dark`).

## What people come here to do

cc-connect is mostly used from a chat app. People open the web UI to set it up, to check on it, or to change something.

| Task | What makes it hard today |
|---|---|
| **1. Connect an agent to a chat app** | A bad folder is only rejected after the credentials are typed in. Manual setup closes without mentioning the restart it needs, and the new project is missing from the list. Nothing confirms that the bot answers |
| **2. Check that everything works** | The dashboard's largest text is the version number. A failed job isn't mentioned, and a failed request can look like an empty page |
| **3. Read or continue a conversation** | Choose a project card, then open a hidden drawer. There is no list across projects, so you must remember which project a chat was in |
| **4. Schedule work, or fix a failed job** | The form asks for a cron expression and a raw session key. On a phone its Save button can be out of reach |
| **5. Change who can use a bot, or how the agent works** | Access is a text field among the project's settings. Providers are defined on one page and linked on another, so a project can say "none configured" while providers exist |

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
| 11 | After adding a project by typing in the credentials, the server answers that a restart is needed, but the window just closes | The new project isn't in the list and nothing says why |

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

## New structure

| Place | The question it answers | Replaces |
|---|---|---|
| **Home** | Is it working, and does anything need me? | Dashboard |
| **Chats** | What was said, and what's next? | Chat list and chat view |
| **Schedule** | What runs by itself, and did it work? | Cron |
| **Projects** | How is each agent connected and set up? | Projects |
| **Settings** | What applies to everything? | System, Providers, Skills |

**A project has four tabs:**

- **Overview:** chat apps and who can use them, recent chats, and the agent, provider, model and permissions.
- **Schedule:** this project's jobs, plus its heartbeat.
- **Skills:** the skills this project's agent has.
- **Settings:** folder, workspaces, display options, delete.

**Settings has four sections:** General, Model providers, Skill catalogue, Config file.

Labels use the reader's words: "chat app" instead of platform, "chat" instead of session, "who can use this bot" instead of `allow_from`. The config file keeps its own names.

### Old links

| Today | New address |
|---|---|
| `/` | `/` |
| `/chat` | `/chats` |
| `/chat/:name?session=:id` | `/chats/:name/:id` |
| `/cron` | `/schedule` |
| `/projects/:name` | unchanged, with `/schedule`, `/skills` and `/settings` below it |
| `/providers` | `/settings/providers` |
| `/skills` | `/settings/skills` |
| `/system` | `/settings` |
| anything else | a "page not found" page with a link home |

Every old address redirects.

## Redesigned flows

### 1. Connect an agent to a chat app

A full page with four steps: **Folder and agent → Chat app → Connect → Try it.**

- Each step says what to do in the other app, and typed values survive going back.
- Leaving "who can use this bot" empty says plainly that anyone can use it.
- The button says it restarts cc-connect, before you press it.
- If the server rejects the folder, you return to that field with everything else kept. Rejecting it in step 1 would need a small new API check.
- The last step waits for your first message, using the existing sessions API. This is the moment you know it works.

| Today | Proposed |
|---|---|
| ![](current/setup-3-desktop-light.webp) | ![](proposed/setup-connect-desktop-light.webp) |
| ![](current/setup-done-desktop-light.webp) | ![](proposed/setup-try-desktop-light.webp) |

### 2. Check that everything works

One status line, then anything that failed with a button to fix it, then recent chats and projects. If the server can't be reached, the page says so instead of showing zeros.

| Today | Proposed |
|---|---|
| ![](current/dashboard-desktop-light.webp) | ![](proposed/home-desktop-light.webp) |

### 3. Read or continue a conversation

Chats from every project sit beside the conversation, with search and a project filter. On a phone the list is one tap away. Replies use the full reading width, Copy works, and Enter is safe with Chinese, Japanese and Korean input.

| Today | Proposed |
|---|---|
| ![](current/chat-view-desktop-light.webp) | ![](proposed/chats-desktop-light.webp) |

### 4. Schedule work, or fix a failed job

One row per job: on or off, the schedule in words, the last result, and Run now always visible. The error sits under the job that failed.

| Today | Proposed |
|---|---|
| ![](current/cron-desktop-light.webp) | ![](proposed/schedule-desktop-light.webp) |

The form asks three questions: what, when and where. "Where" lists real chats by name instead of raw session keys. A cron expression is still possible, and rarely used options are folded away.

| Today | Proposed |
|---|---|
| ![](current/cron-modal-desktop-light.webp) | ![](proposed/schedule-new-desktop-light.webp) |

### 5. Change access or how the agent works

Both are on the project's first tab. Each chat app says in words who can use it and warns when that is anyone. "Change" on the provider row offers every global provider and links the one you choose.

| Today | Proposed |
|---|---|
| ![](current/project-detail-desktop-light.webp) | ![](proposed/project-desktop-light.webp) |

### Settings

Label and explanation on the left, control on the right. Unsaved changes stay in view with Save and Discard.

| Today | Proposed |
|---|---|
| ![](current/system-desktop-light.webp) | ![](proposed/settings-desktop-light.webp) |

### Dark

| Home | Chats | Project |
|---|---|---|
| ![](proposed/home-desktop-dark.webp) | ![](proposed/chats-desktop-dark.webp) | ![](proposed/project-desktop-dark.webp) |

### Phone

| Home | Chats | New job | Project |
|---|---|---|---|
| ![](proposed/home-mobile-light.webp) | ![](proposed/chats-mobile-light.webp) | ![](proposed/schedule-new-mobile-light.webp) | ![](proposed/project-mobile-dark.webp) |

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

## Refactor scope

**Stays:** React, Vite, Tailwind, the router, the state and translation libraries, the `web/src/api` client and every server endpoint. No new runtime dependencies are planned.

**Changes:**

- **Three large files are split.** Provider list (993 lines), project detail (939) and chat view (803) each mix loading, state and layout. Each becomes a small page, a data hook and separate components.
- **One way to load data.** A shared hook gives every page the same loading, empty, error and retry behaviour. This removes the cause of bugs 4 and 5.
- **Logic moves out of components** into plain functions: schedule wording, access wording, chat merging and sorting, old-link mapping. The existing `node --test` setup can test these.
- **Unused pages are removed:** the old Sessions pages (about 770 lines), Bridge and `preview.html`.

**Not tested automatically today:** clicking through pages. I suggest checking each PR in a real browser with a script, and leaving a browser test suite in CI as a separate decision.

## Plan

Each PR can be reviewed and released alone, updates all seven languages, adds tests, and shows before and after screenshots. The app stays usable after every merge, and each PR can be reverted separately until the clean-up.

| # | PR | Reviewer focus |
|---|---|---|
| 1 | Bug fixes only: 1, 3 to 6, 8 to 11 | Behaviour, no visual change |
| 2 | Colour tokens, type, shared controls, focus styles | Look only, nothing moves |
| 3 | Dialogs, confirmations, toasts, loading and error states (bug 7) | Keyboard and phone use |
| 4 | Shared data loading hook, applied to existing pages | Failure cases |
| 5 | New navigation, addresses, redirects, not-found page | Old links |
| 6 | Home | Failures shown first |
| 7 | Schedule list | |
| 8 | Job form | Same request as today |
| 9 | Chats: conversation and message box | Sending, reconnecting |
| 10 | Chats: list across projects | Many projects and chats |
| 11 | Project hub: Overview, Schedule, Skills, Settings | Every current setting still reachable |
| 12 | New project flow | QR and manual setup, restart |
| 13 | Settings: general, providers, skills, config file, and login | Unsaved changes, secrets hidden on screen |
| 14 | Clean-up of unused pages and styles | Deletions only |

PR 1 is useful even if the rest changes. The riskiest are 9, 11 and 12, so they come after the shared parts have settled.

## Decisions for the maintainer

1. **Direction.** Is the five-place structure and the look above right?
2. **Default theme.** It is dark today. I suggest following the device setting for new visitors; saved choices stay.
3. **"Server URL" on login.** It has no effect. I suggest removing it.

## Outside the UI

Not part of this plan; reported for a separate decision.

- **Item 2, two chat tabs.** The bridge keeps one connection per adapter name (`core/bridge.go`), so a proper fix probably needs a server change.
- **Failed platforms look connected.** A QQ platform that failed to start was still reported as `connected: true`. The API assumes "connected" unless the platform reports its own health (`core/management.go`).
- **List order changes.** `/skills` returns projects in random order, and the dashboard's project order also changed between loads. The UI can sort them.
- **Secrets are sent to the browser.** `/config` and `/providers` return API keys and tokens in full to a logged-in user, and System shows them under Raw config. The new config tab can hide them on screen, but they would still be sent.
