import assert from 'node:assert/strict';
import test from 'node:test';
import en from '../../i18n/locales/en.json' with { type: 'json' };
import { commandQuery, commands, findCommands, opensPanel } from './commands.js';

const label = (key) => key.split('.').reduce((o, part) => o[part], en);
const find = (query) => findCommands(query, label).map((c) => c.cmd);

test('every command has a name', () => {
  for (const { cmd, labelKey } of commands) assert.equal(typeof label(labelKey), 'string', cmd);
});

test('commands are looked for only while one is typed', () => {
  assert.equal(commandQuery('/'), '');
  assert.equal(commandQuery('/mod'), 'mod');
  for (const text of ['', 'hello', 'a /mod', '/model opus', '/new\n']) assert.equal(commandQuery(text), null, text);
});

test('commands that start with the text come first', () => {
  assert.equal(find('').length, commands.length);
  assert.deepEqual(find('mode'), ['/model', '/mode', '/delete-mode']);
  assert.deepEqual(find('DIAG'), ['/doctor']);
  assert.deepEqual(find('nothing'), []);
});

test('answers open in a dialog, except for commands that change the chat', () => {
  assert.equal(opensPanel('/model'), '/model');
  assert.equal(opensPanel(' /model opus'), '/model');
  for (const text of ['/new', '/stop', '/custom', 'model', '/models']) assert.equal(opensPanel(text), null, text);
});
