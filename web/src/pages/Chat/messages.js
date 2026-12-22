// The messages on screen: first the saved ones, then what arrives over the bridge.

let count = 0;
const live = (message, now) => ({ id: `live-${++count}`, timestamp: now.toISOString(), ...message });

export const fromHistory = (history) => (history ?? []).map((entry, i) => ({ id: `saved-${i}`, ...entry }));

export const ownMessage = (content, now = new Date()) => live({ role: 'user', content }, now);

/** Changes the message with this handle, else the one being written. Null when there is neither. */
function change(messages, handle, changes) {
  let at = handle ? messages.findIndex((m) => m.handle === handle) : -1;
  if (at < 0) at = messages.findIndex((m) => m.streaming);
  if (at < 0) return null;
  return changes ? messages.map((m, i) => (i === at ? { ...m, ...changes } : m)) : messages.filter((_, i) => i !== at);
}

/**
 * The messages after a frame from the bridge. `handle` is the name given to the message that a `preview_start` begins.
 * Returns the same array when the frame changes nothing.
 */
export function applyFrame(messages, frame, handle, now = new Date()) {
  const add = (message) => [...messages, live({ role: 'assistant', content: '', ...message }, now)];
  switch (frame.type) {
    case 'reply':
      return change(messages, '', { content: frame.content, streaming: false }) ?? add({ content: frame.content });
    case 'reply_stream': {
      const written = { content: frame.full_text, streaming: !frame.done };
      return change(messages, '', written) ?? add(written);
    }
    case 'card':
      return add({ card: frame.card });
    case 'buttons':
      return add({ content: frame.content, buttons: frame.buttons });
    case 'preview_start':
      return add({ content: frame.content, streaming: true, handle });
    case 'update_message':
      return change(messages, frame.preview_handle, { content: frame.content }) ?? messages;
    case 'delete_message':
      return change(messages, frame.preview_handle) ?? messages;
    // The turn is over, also when its last text came as an update.
    case 'typing_stop':
      return messages.some((m) => m.streaming) ? messages.map((m) => (m.streaming ? { ...m, streaming: false } : m)) : messages;
    default:
      return messages;
  }
}

const PAUSE_MS = 30 * 60_000;
const time = (message) => {
  const value = Date.parse(message?.timestamp ?? '');
  // Go writes a missing time as the year 1.
  return value > 0 ? value : NaN;
};

/** Whether to show the time above a message: at the start, on another day and after a long pause. */
export function startsNewTime(previous, message) {
  const at = time(message);
  if (Number.isNaN(at)) return false;
  const before = time(previous);
  return Number.isNaN(before) || at - before > PAUSE_MS || new Date(at).toDateString() !== new Date(before).toDateString();
}
