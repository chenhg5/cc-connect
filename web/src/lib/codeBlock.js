/** Text of rendered children. Highlighted code arrives as nested elements, not as a string. */
export function nodeText(node) {
  if (node === null || node === undefined || typeof node === 'boolean') return '';
  if (Array.isArray(node)) return node.map(nodeText).join('');
  if (typeof node === 'object') return nodeText(node.props?.children);
  return String(node);
}

/** Language of a fenced block. The highlighter adds its own class: "hljs language-go". */
export function codeLanguage(className) {
  return /(?:^|\s)language-(\S+)/.exec(className || '')?.[1] ?? '';
}
