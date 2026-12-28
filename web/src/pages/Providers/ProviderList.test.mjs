import assert from 'node:assert/strict';
import { after, before, test } from 'node:test';
import { refusal, startApp } from '../../testBrowser.mjs';

let app;
before(async () => { app = await startApp(); });
after(async () => { await app?.close(); });

const secret = 'open db: api_key=sk-test-1234567890abcdef: no such file';

for (const [what, answer, advice] of [
  ['reported by cc-connect', { providers: [], available: false, error: secret }, 'Check that CC-Switch is installed'],
  ['from a failed request', refusal(500, secret), 'cc-connect answered with an error'],
]) {
  test(`a CC-Switch problem ${what} is explained, and its text stays behind Details`, async () => {
    const page = await app.open('/settings/providers', { api: { '/providers/cc-switch': answer } });
    await page.getByRole('button', { name: 'Import from CC-Switch' }).click();
    const alert = page.getByRole('alert');
    await alert.getByText("The CC-Switch providers couldn't be read").waitFor();
    await alert.getByText(advice).waitFor();
    // innerText leaves out what isn't shown.
    assert.doesNotMatch(await page.evaluate(() => document.body.innerText), /sk-test|api_key/);
    await alert.getByText('Details').click();
    assert.match(await alert.innerText(), /sk-test-1234567890abcdef/);
    await alert.getByRole('button', { name: 'Copy details' }).waitFor();
    await page.context().close();
  });
}
