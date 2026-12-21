# Web UI redesign: audit and proposal

Status: waiting for approval. Nothing in `web/` has changed yet.

The proposal changes how the UI is organised, not only how it looks:

- **Five places instead of seven**, each with one job: Home, Chats, Schedule, Projects, Settings.
- **A project becomes one hub** for its chat apps, access, agent, jobs and skills.
- **Adding a project ends when the bot answers**, not when a form closes.
- **It lands in 15 small PRs.** The existing API and old links keep working throughout.

Four decisions are needed; they are [near the end](#decisions-for-the-maintainer).

All screenshots use the real binary built from `main` with invented demo data, at 1440 px and 390 px wide. `current/` has today's pages, `proposed/` has the mockups in both themes and sizes, `share/` has overview images, and `mockups/` has the clickable HTML.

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

## Direction

**A quiet, native-feeling app.** Flat surfaces, compact controls and thin separators instead of cards. The interface is black, white and grey; colour appears only when something needs attention.

### Design rules

Every later PR is checked against these.

1. **Icons:** one set, [Phosphor](https://phosphoricons.com) Regular (MIT licence), at three sizes only: 16 px inside controls, 18 px beside text, 22 px for phone navigation. No hand-drawn or mixed-in SVGs, and no icon used as decoration. The "…" icon uses the bold weight, because its dots disappear otherwise.
2. **No emoji** anywhere in the UI, including labels, translations and empty states. Text symbols such as ✓, ✗ and ✏ used as icons are replaced too.
3. **No highly saturated colours.** The base is black, white and grey. The accent is quiet and used for focus rings and links inside text. Red and amber are muted and mean "failed" and "check this".
4. **Colour is never the only signal.** Failures also have an icon and a word.
5. **Native feel:** the device's font, familiar behaviour, and hover, pressed, focused and disabled states on every control. The controls themselves are ours, see rule 10.
6. **Quiet motion:** 160 ms at most, and none when the device asks for reduced motion.
7. **Lists before cards.** Shadows only on things that float.
8. **Readable:** text contrast of at least 4.5:1, 44 px touch targets on phones, and nothing that works only on hover.
9. **Friendly errors.** Say what happened and what to do next, in plain words. Raw output is never the message: it sits behind "Details", with a copy button. The style is calm: normal text on a grey surface, with only a small icon in muted red. No blocks of red text.
10. **Our own controls.** No browser-drawn dropdowns, time or date pickers, number spinners, checkboxes or `alert` and `confirm` boxes. Each custom control must match the native one for keyboard, focus, screen readers and phones before it replaces it.
11. **One scale, aligned.** Five text sizes: 12, 13, 14, 16 and 20 px. Two control heights: 32 px standard and 28 px in rows, or 44 and 36 px on phones. Things in the same column share an edge, and things in the same row share a height.

**Why Phosphor.** The UI uses Lucide today, at 19 different sizes from 4 to 200 px. Compared side by side at the sizes we need, Lucide looks heavier and Phosphor's lines are finer and more even. It adds one npm package, and only the icons used are bundled. Staying with Lucide at fixed sizes is the fallback if a new package isn't wanted.

![The icons used](proposed/icons-desktop-light.webp)

### Reference: what we take from it

The maintainer shared [a post of six sidebar designs by Dobroslav Radosavljevič](https://x.com/dobroslav_dev/status/2133953775572595088). Only the post's public embed was readable, and it shows cropped previews. The designer's profile on X needs a login, and their Dribbble page didn't show enough detail to learn from.

| Seen in the preview | How it's used here |
|---|---|
| Near-black, white and warm off-white surfaces, with almost no colour | All three palettes, and dark ink switches instead of blue ones |
| Fine, even line icons | Phosphor Regular |
| Counts and times lined up on the right of each row | Project rows in the sidebar show their last activity; lists do the same |
| Two-line rows: a name, then a quieter detail | Chats, projects and jobs |
| A sidebar that shows live state, not only links | Failed jobs and recent activity |

Not taken: its layouts, uppercase monospaced headings (they don't work in Chinese or Japanese), company logos, cards and background photos.

### Errors

![Errors: an action, a page, a field](proposed/errors-desktop-light.webp)

| Where | What people see |
|---|---|
| An action failed | A notice beside the action. What they typed stays |
| A page could not load | The reason and Try again, never an empty list |
| A field needs a change | One sentence under the field |
| A job failed | A plain sentence in its row, with Details for the output |

![A failed job with its details open](proposed/schedule-error-desktop-light.webp)

One small function in the UI turns known failures (no connection, wrong token, timeout, not found, not allowed) into these sentences in all seven languages. Anything else gets a general sentence, with the server's text under Details.

### Dropdowns, time and buttons

| Dropdown | Time |
|---|---|
| ![](proposed/schedule-select-desktop-light.webp) | ![](proposed/schedule-time-desktop-light.webp) |

![Buttons, fields and text sizes](proposed/buttons-desktop-light.webp)

- **Dropdown:** arrow keys, Home, End, Enter and Escape work, and typing a name jumps to it. On phones the list rises from the bottom with 44 px rows.
- **Time:** type it (`9`, `930` and `9:30` all work), step it with the arrow keys, or pick it from the two lists. An impossible time goes back to the last good one.
- **Date:** no screen needs one today. If one does, its picker follows the same pattern.
- **Buttons:** main, other, quiet and delete, in two sizes. At most one main button per view.

They are built on the browser's popover and dialog features, which provide layering and Escape, so no component library is added.

### Colour: Graphite

The maintainer chose **A. Graphite**. The other two stay here for the record.

![Three palettes on the Schedule page](share/palettes-schedule.png)

| | A. Graphite (chosen) | B. Paper | C. Mist |
|---|---|---|---|
| Surfaces | white and neutral grey | warm off-white | white and cool grey |
| Main buttons and switches | near-black, near-white in dark | warm ink | quiet slate blue |
| Character | clearest and most neutral | softest | the only one with a visible accent |

More comparisons: [chats](share/palettes-chats.png), [settings](share/palettes-settings.png), [phone](share/palettes-mobile.png).

**Graphite tokens**

| Token | Light | Dark | Use |
|---|---|---|---|
| background | `#ffffff` | `#1a1a1b` | content |
| sidebar | `#f5f5f5` | `#212122` | navigation |
| group | `#f6f6f6` | `#232324` | form groups, code |
| line | `#e4e4e4` | `#323234` | separators |
| text | `#1d1d1e` | `#ebebec` | main text |
| text-2 | `#58585a` | `#b3b3b5` | supporting text |
| text-3 | `#676769` | `#9b9b9e` | times, hints |
| primary | `#262627` | `#e6e6e7` | main button |
| switch | `#2c2c2e` | `#d9d9db` | switches |
| accent | `#465264` | `#b3bfce` | focus, links inside text |
| danger | `#9c443c` | `#dfa199` | failures, delete |
| warning | `#7a5c28` | `#cfb58a` | open access |

Enabled text in the mockups measures at least 4.5:1 in both themes, in all three palettes on the screens checked.

### Native interactions

The mockups are a small clickable prototype. Open `mockups/home.html` in a browser; add `?theme=dark` or `?p=paper` / `?p=mist`.

- **Familiar controls.** Custom dropdowns and time picker that behave like the device's own. Dialogs are styled `<dialog>` elements, which provide focus trapping and Escape.
- **Search and commands** with ⌘K or Ctrl K, for chats, projects and actions.
- **One menu, two ways in:** the "…" button and right-click open the same menu.
- **Every control has** hover, pressed, focused and disabled states. The focus ring appears for keyboard use.
- **On a phone:** a tab bar at the bottom, a back button, forms and menus that rise from the bottom, and 44 px touch targets.

| Search and commands | Item menu |
|---|---|
| ![](proposed/command-desktop-light.webp) | ![](proposed/schedule-menu-desktop-light.webp) |

![Control states and keyboard shortcuts](proposed/controls-desktop-light.webp)

Single-letter shortcuts are ignored while typing and need an off switch in Settings, which isn't drawn yet. The browser keeps ⌘N, ⌘T, ⌘W and ⌘1 to ⌘9, so the UI doesn't use them.

### Details

- **Spacing:** 4 px steps, 8 px inside a group, 32 px between sections. Titles, lists and buttons share the same left and right edges.
- **Type:** 16 px page and dialog titles, 14 body and chat text, 13 buttons and supporting text, 12 captions. Phones use 20 px page titles and 16 px inputs, so iOS doesn't zoom in.
- **Controls:** buttons and fields are 32 px, or 28 px inside rows; 44 and 36 px on phones, with a larger touch area around the 36 px ones.
- **Times:** `Now`, `16:02`, `Yesterday`, `7 Dec`, then the year for older ones, in the reader's language. Digits are equal width so columns line up.
- **Long names** end in "…" and show in full on hover or in the detail page. Error details wrap and are never cut.
- **Loading** shows the shape of the list. **Empty** says what belongs there and offers the first action. **Errors** say what failed and offer Try again, and never look like an empty list.

![Loading, empty, error and long content](proposed/states-desktop-light.webp)

## New structure

| Place | The question it answers | Replaces |
|---|---|---|
| **Home** | Is it working, and does anything need me? | Dashboard |
| **Chats** | What was said, and what's next? | Chat list and chat view |
| **Schedule** | What runs by itself, and did it work? | Cron |
| **Projects** | How is each agent connected and set up? | Projects |
| **Settings** | What applies to everything? | System, Providers, Skills |

On desktop the sidebar also lists each project, with its last activity, so one click opens it. On a phone the five places are a tab bar.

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

One row per job: on or off, the schedule in words and the last result. Run now is always visible on desktop; on a phone, tap the job to open it. The error sits under the job that failed.

| Today | Proposed |
|---|---|
| ![](current/cron-desktop-light.webp) | ![](proposed/schedule-desktop-light.webp) |

The form asks three questions: what, when and where. "Where" lists real chats by name instead of raw session keys. A cron expression is still possible, and rarely used options are folded away.

| Today | Proposed |
|---|---|
| ![](current/cron-modal-desktop-light.webp) | ![](proposed/schedule-new-desktop-light.webp) |

### 5. Change access or how the agent works

Both are on the project's first tab. Each chat app says in words who can use it and warns when that is anyone. The provider list offers every global provider and links the one you choose.

| Today | Proposed |
|---|---|
| ![](current/project-detail-desktop-light.webp) | ![](proposed/project-desktop-light.webp) |

### Settings

Label and explanation on the left, control on the right, in groups. Unsaved changes stay in view with Save and Discard.

| Today | Proposed |
|---|---|
| ![](current/system-desktop-light.webp) | ![](proposed/settings-desktop-light.webp) |

### Dark

| Home | Chats | Project |
|---|---|---|
| ![](proposed/home-desktop-dark.webp) | ![](proposed/chats-desktop-dark.webp) | ![](proposed/project-desktop-dark.webp) |

### Phone

![Phone screens in light and dark](share/overview-mobile.png)

## Refactor scope

**Stays:** React, Vite, Tailwind, the router, the state and translation libraries, the `web/src/api` client and every server endpoint. The icon package is the only dependency that changes.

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
| 2 | Colour tokens, text and control sizes, icons, buttons, dropdown and time picker | Look only, nothing moves |
| 3 | Dialogs, menus, confirmations, toasts, loading states and friendly errors (bug 7) | Keyboard and phone use |
| 4 | Shared data loading hook, applied to existing pages | Failure cases |
| 5 | New navigation, phone tab bar, addresses, redirects, not-found page | Old links |
| 6 | Home | Failures shown first |
| 7 | Schedule list | |
| 8 | Job form | Same request as today |
| 9 | Chats: conversation and message box | Sending, reconnecting |
| 10 | Chats: list across projects | Many projects and chats |
| 11 | Project hub: Overview, Schedule, Skills, Settings | Every current setting still reachable |
| 12 | New project flow | QR and manual setup, restart |
| 13 | Settings: general, providers, skills, config file, and login | Unsaved changes, secrets hidden on screen |
| 14 | Search and commands, keyboard shortcuts | No conflict with browser or typing |
| 15 | Clean-up of unused pages and styles | Deletions only |

PR 1 is useful even if the rest changes. The riskiest are 9, 11 and 12, so they come after the shared parts have settled.

## Decisions for the maintainer

**Decided:** palette A (Graphite); rules 9 to 11; PR 1 can start.

**Open:**

1. **Default theme.** It is dark today. I suggest following the device setting for new visitors; saved choices stay.
2. **"Server URL" on login.** It has no effect. I suggest removing it.

## Outside the UI

Not part of this plan; reported for a separate decision.

- **Item 2, two chat tabs.** The bridge keeps one connection per adapter name (`core/bridge.go`), so a proper fix probably needs a server change.
- **Failed platforms look connected.** A QQ platform that failed to start was still reported as `connected: true`. The API assumes "connected" unless the platform reports its own health (`core/management.go`).
- **List order changes.** `/skills` returns projects in random order, and the dashboard's project order also changed between loads. The UI can sort them.
- **Secrets are sent to the browser.** `/config` and `/providers` return API keys and tokens in full to a logged-in user, and System shows them under Raw config. The new config tab can hide them on screen, but they would still be sent.
