import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtemp, readdir, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { test } from 'node:test';

/** Runs `code` in its own Node, with an empty folder for temporary files, until it ends by itself. */
async function run(code, env) {
  const temp = await mkdtemp(path.join(tmpdir(), 'cc-connect-child-'));
  try {
    const child = spawn(process.execPath, ['--input-type=module', '-e', code], {
      env: { ...process.env, TMPDIR: temp, TEMP: temp, ...env },
      stdio: ['ignore', 'ignore', 'pipe'],
    });
    let errors = '';
    child.stderr.on('data', (chunk) => { errors += chunk; });
    const timer = setTimeout(() => child.kill('SIGKILL'), 20_000);
    const [exitCode, signal] = await new Promise((resolve) => child.on('close', (...result) => resolve(result)));
    clearTimeout(timer);
    return { exitCode, signal, errors, left: (await readdir(temp)).filter((name) => name.startsWith('cc-connect')) };
  } finally {
    await rm(temp, { recursive: true, force: true });
  }
}

const start = `const { startApp } = await import(${JSON.stringify(new URL('./testBrowser.mjs', import.meta.url).href)}); await startApp();`;

for (const [what, program] of [['is missing', '/no/such/chrome'], ['refuses to start', process.execPath]]) {
  test(`when Chrome ${what}, the run ends with advice and leaves nothing behind`, async () => {
    const { exitCode, signal, errors, left } = await run(start, { CHROME_PATH: program });
    assert.equal(signal, null, 'still running after 20 s');
    assert.equal(exitCode, 1);
    assert.match(errors, /need Google Chrome.*set CHROME_PATH/);
    assert.deepEqual(left, []);
  });
}

test('when a later step fails, Chrome is closed and the run ends with the error', async () => {
  const breakLater = `
    const { chromium } = await import('playwright-core');
    const launch = chromium.launch.bind(chromium);
    chromium.launch = async (options) => {
      const browser = await launch(options);
      process.env.TMPDIR = process.env.TEMP = '/no/such/folder';
      return browser;
    };`;
  const { exitCode, signal, errors } = await run(breakLater + start);
  assert.equal(signal, null, 'still running after 20 s');
  assert.equal(exitCode, 1);
  assert.match(errors, /ENOENT.*no\/such\/folder/);
});
