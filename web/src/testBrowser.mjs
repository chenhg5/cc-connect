// Runs the built app in Chrome for tests that need real layout, focus or painting. API calls get fixed answers.
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { build, preview } from 'vite';

const root = fileURLToPath(new URL('../', import.meta.url));

/** Builds and serves the app. `open` returns a page; `outDir` has the built files. */
export async function startApp() {
  const outDir = await mkdtemp(path.join(tmpdir(), 'cc-connect-web-'));
  await build({ root, logLevel: 'silent', build: { outDir, emptyOutDir: true } });
  const server = await preview({ root, logLevel: 'silent', build: { outDir }, preview: { port: 0, host: '127.0.0.1' } });
  const url = `http://127.0.0.1:${server.httpServer.address().port}`;
  const browser = await chromium.launch({ channel: 'chrome' });

  return {
    outDir,
    url,
    /**
     * Opens a page that is signed in. `api` maps a path such as '/projects' to its data; other paths answer `{}`.
     * `storage` is saved in the browser first, and `prepare` runs before the page loads.
     */
    async open(route, { api = {}, storage = {}, prepare, waitUntil = 'networkidle', ...options } = {}) {
      const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, locale: 'en-US', ...options });
      const page = await context.newPage();
      page.setDefaultTimeout(10_000);
      await page.addInitScript((items) => {
        for (const [key, value] of Object.entries(items)) localStorage.setItem(key, value);
      }, { cc_token: 'test', cc_lang: 'en', ...storage });
      await page.route('**/api/v1/**', (request) => {
        const name = new URL(request.request().url()).pathname.replace('/api/v1', '');
        return request.fulfill({ json: { ok: true, data: api[name] ?? {} } });
      });
      await prepare?.(page);
      await page.goto(url + route, { waitUntil });
      return page;
    },
    async close() {
      await browser.close();
      await server.close();
      await rm(outDir, { recursive: true, force: true });
    },
  };
}
