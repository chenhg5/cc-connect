import test from 'node:test';
import assert from 'node:assert/strict';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import Markdown from 'react-markdown';
import rehypeHighlight from 'rehype-highlight';
import { codeLanguage, nodeText } from './codeBlock.js';

const source = 'func add(a, b int) int {\n\treturn a + b // "<sum>"\n}\n';

test('the full source of a highlighted block can be copied, and its language is named', () => {
  let code;
  const pre = ({ children }) => {
    code = children.props;
    return null;
  };
  renderToStaticMarkup(createElement(
    Markdown,
    { rehypePlugins: [rehypeHighlight], components: { pre } },
    `\`\`\`go\n${source}\`\`\``,
  ));

  assert.notEqual(typeof code.children, 'string', 'the block should be highlighted');
  assert.equal(nodeText(code.children), source);
  assert.equal(codeLanguage(code.className), 'go');
});

test('codeLanguage handles plain, missing and symbol names', () => {
  assert.equal(codeLanguage('language-c++'), 'c++');
  assert.equal(codeLanguage('hljs'), '');
  assert.equal(codeLanguage(undefined), '');
});
