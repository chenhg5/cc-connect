/** Index to highlight after a navigation key, or null when the key doesn't move the highlight. Wraps at the ends. */
export function moveHighlight(key, index, count) {
  if (count === 0) return null;
  switch (key) {
    case 'ArrowDown': return (index + 1) % count;
    case 'ArrowUp': return (index - 1 + count) % count;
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

/** Where to put a popup of `popup` size next to `anchor`: below it, or above when only that side has room. */
export function placePopup(anchor, popup, viewport, gap = 4, margin = 8) {
  const below = anchor.bottom + gap;
  const above = anchor.top - gap - popup.height;
  const top = below + popup.height > viewport.height - margin && above >= margin ? above : below;
  const left = Math.max(margin, Math.min(anchor.left, viewport.width - popup.width - margin));
  return { top, left };
}
