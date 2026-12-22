/**
 * Index to highlight after a navigation key, or null when the key doesn't move the highlight. Wraps at the ends.
 * An index of -1 means that nothing is highlighted yet.
 */
export function moveHighlight(key, index, count) {
  if (count === 0) return null;
  switch (key) {
    case 'ArrowDown': return (index + 1) % count;
    case 'ArrowUp': return index <= 0 ? count - 1 : index - 1;
    case 'PageDown': return Math.min(index + 8, count - 1);
    case 'PageUp': return Math.max(index - 8, 0);
    case 'Home': return 0;
    case 'End': return count - 1;
    default: return null;
  }
}

/** Index of the first label after `index` that starts with the typed text, or -1. One repeated letter steps through its matches. */
export function findByText(labels, typed, index) {
  const text = typed.toLowerCase();
  const repeated = text.length > 1 && [...text].every((c) => c === text[0]);
  const query = repeated ? text[0] : text;
  // A longer text may still match the highlighted option; a single letter moves on.
  const start = query.length > 1 ? index : index + 1;
  for (let i = 0; i < labels.length; i++) {
    const at = (Math.max(start, 0) + i) % labels.length;
    if (labels[at].trim().toLowerCase().startsWith(query)) return at;
  }
  return -1;
}

/**
 * Where to put a popup of `popup` size next to `anchor`: below it, or above when it only fits there.
 * When it fits on neither side it goes on the roomier one, and `maxHeight` keeps it on screen.
 */
export function placePopup(anchor, popup, viewport, gap = 4, margin = 8) {
  const most = viewport.height - 2 * margin;
  const roomBelow = Math.min(viewport.height - margin - anchor.bottom - gap, most);
  const roomAbove = Math.min(anchor.top - gap - margin, most);
  const below = popup.height <= roomBelow || roomBelow >= roomAbove;
  const maxHeight = Math.max(below ? roomBelow : roomAbove, 0);
  const height = Math.min(popup.height, maxHeight);
  // The anchor may be scrolled out of view, so keep the popup itself inside.
  const wanted = below ? anchor.bottom + gap : anchor.top - gap - height;
  const top = Math.max(margin, Math.min(wanted, viewport.height - margin - height));
  const left = Math.max(margin, Math.min(anchor.left, viewport.width - popup.width - margin));
  return { top, left, maxHeight };
}
