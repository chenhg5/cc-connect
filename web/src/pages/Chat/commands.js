const inGroup = (group, names) => names.map((name) => (
  { cmd: `/${name}`, labelKey: `cmd.${name === 'delete-mode' ? 'deleteMode' : name}`, group }
));

export const commands = [
  ...inGroup('session', ['new', 'list', 'switch', 'current', 'history', 'stop']),
  ...inGroup('settings', ['model', 'reasoning', 'mode', 'lang', 'provider']),
  ...inGroup('info', ['status', 'help', 'doctor', 'version', 'whoami', 'commands']),
  ...inGroup('advanced', ['dir', 'cron', 'heartbeat', 'alias', 'config', 'skills', 'upgrade', 'delete-mode']),
];

/** What is typed after the slash while it can still become a command, else null. */
export const commandQuery = (text) => /^\/(\S*)$/.exec(text)?.[1] ?? null;

/** Commands that start with the query come first, then those that contain it or have it in their name. */
export function findCommands(query, label) {
  const q = query.toLowerCase();
  const starts = commands.filter((c) => c.cmd.startsWith(`/${q}`));
  const others = commands.filter((c) => !starts.includes(c) && (c.cmd.includes(q) || label(c.labelKey).toLowerCase().includes(q)));
  return [...starts, ...others];
}

// These change the chat, so their answer belongs in it.
const inChat = ['/new', '/stop', '/switch', '/delete-mode', '/upgrade'];

/** The command whose answer opens in a dialog instead of the chat, or null. */
export function opensPanel(text) {
  const [cmd] = text.trim().split(/\s/);
  return commands.some((c) => c.cmd === cmd) && !inChat.includes(cmd) ? cmd : null;
}
