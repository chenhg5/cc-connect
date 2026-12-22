import { isValidElement, useState, type HTMLAttributes, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { CheckIcon, CopyIcon } from '@phosphor-icons/react';
import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import rehypeHighlight from 'rehype-highlight';
import { IconButton } from '@/components/ui';
import { copyText } from '@/lib/clipboard';
import { codeLanguage, nodeText } from '@/lib/codeBlock';

/** Copies a text and says so for two seconds. */
export function CopyButton({ text, className }: { text: string; className?: string }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  const name = t(copied ? 'common.copied' : 'sessions.copy');
  const copy = async () => {
    if (!await copyText(text)) return;
    setCopied(true);
    setTimeout(() => setCopied(false), 2000);
  };
  return (
    <IconButton
      size="sm"
      label={name}
      className={className}
      onClick={copy}
    >
      {copied ? <CheckIcon size={16} /> : <CopyIcon size={16} />}
    </IconButton>
  );
}

function CodeBlock({ children }: { children?: ReactNode }) {
  const code = isValidElement<{ className?: string; children?: ReactNode }>(children) ? children.props : {};
  return (
    <div className="not-prose my-4 overflow-hidden rounded-lg bg-group">
      <div className="flex h-11 items-center justify-between pl-3 pr-1 text-ui text-ink-2 md:h-9">
        {codeLanguage(code.className)}
        <CopyButton className="ml-auto" text={nodeText(code.children).replace(/\n$/, '')} />
      </div>
      <pre tabIndex={0} className="overflow-x-auto px-3 pb-3 font-mono text-ui -outline-offset-2">{children}</pre>
    </div>
  );
}

function Code({ children, className }: HTMLAttributes<HTMLElement>) {
  // Highlighted code has a class; code in a block without a language doesn't, and the block resets the look.
  return <code className={className ?? 'inline-code'}>{children}</code>;
}

const components: Components = {
  pre: ({ children }) => <CodeBlock>{children}</CodeBlock>,
  code: ({ children, className }) => <Code className={className}>{children}</Code>,
  table: ({ children }) => <div className="my-4 overflow-x-auto"><table className="!my-0">{children}</table></div>,
  // A link must not take the open chat away.
  a: ({ children, href, title }) => <a href={href} title={title} target="_blank" rel="noreferrer">{children}</a>,
};

interface TextNode { type: string; value?: string; children?: TextNode[] }

/** Keeps single line breaks, as chat apps do. Markdown would join the lines. */
function keepLineBreaks() {
  const split = (node: TextNode) => {
    node.children = node.children?.flatMap((child) => {
      split(child);
      if (child.type !== 'text' || !child.value?.includes('\n')) return [child];
      return child.value.split('\n').flatMap((value, i) => [...(i ? [{ type: 'break' }] : []), ...(value ? [{ type: 'text', value }] : [])]);
    });
  };
  return split;
}

/** What an agent writes. Lines of text stay short enough to read; code and tables have the whole width. */
export default function Markdown({ children }: { children: string }) {
  return (
    <div className="chat-text prose max-w-none text-base md:text-sm [&>:is(p,ul,ol,blockquote)]:max-w-[720px]">
      <ReactMarkdown remarkPlugins={[remarkGfm, keepLineBreaks]} rehypePlugins={[rehypeHighlight]} components={components}>{children}</ReactMarkdown>
    </div>
  );
}
