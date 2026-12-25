// Runs the built app in Chrome for tests that need real layout, focus or painting. API calls get fixed answers.
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { build, preview } from 'vite';

const root = fileURLToPath(new URL('../', import.meta.url));

class Refusal {
  constructor(status, message) {
    this.status = status;
    this.message = message;
  }
}

/** An error answer from the API. */
export const refusal = (status, message) => new Refusal(status, message);

async function launchChrome() {
  const executablePath = process.env.CHROME_PATH;
  try {
    return await chromium.launch(executablePath ? { executablePath } : { channel: 'chrome' });
  } catch (cause) {
    throw new Error(
      `The browser tests need Google Chrome, and ${executablePath ? `CHROME_PATH (${executablePath})` : 'it'} couldn't be started. `
      + 'Install it, or set CHROME_PATH to the program file of a Chrome or Chromium.',
      { cause },
    );
  }
}

/**
 * Builds and serves the app. `open` returns a page; `outDir` has the built files.
 * When something can't be started, the parts already running are stopped, so that the test run ends with the error.
 */
export async function startApp() {
  const started = [];
  const close = () => Promise.allSettled(started.splice(0).map((stop) => stop()));
  try {
    // First, because it is the part that may be missing.
    const browser = await launchChrome();
    started.push(() => browser.close());
    const outDir = await mkdtemp(path.join(tmpdir(), 'cc-connect-web-'));
    started.push(() => rm(outDir, { recursive: true, force: true }));
    await build({ root, logLevel: 'silent', build: { outDir, emptyOutDir: true } });
    const server = await preview({ root, logLevel: 'silent', build: { outDir }, preview: { port: 0, host: '127.0.0.1' } });
    started.push(() => server.close());
    return { ...appIn(browser, `http://127.0.0.1:${server.httpServer.address().port}`), outDir, close };
  } catch (error) {
    await close();
    throw error;
  }
}

function appIn(browser, url) {
  return {
    url,
    /**
     * Opens a page that is signed in. `api` maps a path such as '/projects' to its data, or to a function of the
     * method that returns the data or a `refusal`. Other paths answer `{}`.
     * `storage` is saved in the browser first, and `prepare` runs before the page loads.
     */
    async open(route, { api = {}, storage = {}, prepare, waitUntil = 'networkidle', ...options } = {}) {
      const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, locale: 'en-US', reducedMotion: 'reduce', ...options });
      const page = await context.newPage();
      page.setDefaultTimeout(10_000);
      await page.addInitScript((items) => {
        for (const [key, value] of Object.entries(items)) localStorage.setItem(key, value);
      }, { cc_token: 'test', cc_lang: 'en', ...storage });
      await page.route('**/api/v1/**', (request) => {
        const name = new URL(request.request().url()).pathname.replace('/api/v1', '');
        const answer = typeof api[name] === 'function' ? api[name](request.request().method()) : api[name];
        if (answer instanceof Refusal) {
          return request.fulfill({ status: answer.status, json: { ok: false, error: answer.message } });
        }
        return request.fulfill({ json: { ok: true, data: answer ?? {} } });
      });
      await prepare?.(page);
      await page.goto(url + route, { waitUntil });
      return page;
    },
  };
}

/**
 * What is smaller to the finger than 44 by 44 pixels, as "name width×height". Looks at what a tap would really hit,
 * from the middle outwards, so an area around a small button counts and one that something else covers doesn't.
 */
export const smallTargets = (scope) => scope.evaluate((root) => {
  const found = [];
  for (const node of root.querySelectorAll('button, a, summary, [role=combobox], input, textarea')) {
    if (node.disabled || !node.checkVisibility({ visibilityProperty: true }) || node.closest('.sr-only')) continue;
    node.scrollIntoView({ block: 'center', inline: 'center' });
    const box = node.getBoundingClientRect();
    const [x, y] = [box.left + box.width / 2, box.top + box.height / 2];
    const hits = (dx, dy) => {
      const hit = document.elementFromPoint(x + dx, y + dy);
      return hit !== null && (node.contains(hit) || (hit.closest('label') !== null && hit.closest('label').control === node));
    };
    const reach = (dx, dy) => { let n = 0; while (n < 44 && hits(dx * (n + 0.5), dy * (n + 0.5))) n += 0.5; return n; };
    // Outside the window, such as a link that only shows up with the keyboard.
    if (document.elementFromPoint(x, y) === null) continue;
    const [width, height] = [reach(-1, 0) + reach(1, 0), reach(0, -1) + reach(0, 1)];
    if (width < 43 || height < 43) found.push(`${node.getAttribute('aria-label') || node.innerText?.trim() || node.id} ${Math.round(width)}×${Math.round(height)}`);
  }
  return found;
});
