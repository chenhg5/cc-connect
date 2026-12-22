import { isValidElement, useState, type HTMLAttributes, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { CheckIcon, CopyIcon } from '@phosphor-icons/react';
import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import rehypeHighlight from 'rehype-highlight';
import { copyText } from '@/lib/clipboard';
import { codeLanguage, nodeText } from '@/lib/codeBlock';
import { cn } from '@/lib/utils';

/** Copies a text and says so for two seconds. */
export function CopyButton({ text, label, className }: { text: string; label?: boolean; className?: string }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);
  const name = t(copied ? 'common.copied' : 'sessions.copy');
  const copy = async () => {
    if (!await copyText(text)) return;
    setCopied(true);
    setTimeout(() => setCopied(false), 2000);
  };
  return (
    <button
      type="button"
      onClick={copy}
      aria-label={label ? undefined : name}
      className={cn(
        'flex h-11 min-w-11 shrink-0 items-center justify-center gap-1.5 rounded-md text-ui text-ink-2 transition-colors duration-100 hover:bg-hover hover:text-ink active:bg-press md:h-7 md:min-w-7',
        label && 'px-2',
        className,
      )}
    >
      {copied ? <CheckIcon size={16} /> : <CopyIcon size={16} />}
      {label && name}
    </button>
  );
}

function CodeBlock({ children }: { children?: ReactNode }) {
  const code = isValidElement<{ className?: string; children?: ReactNode }>(children) ? children.props : {};
  return (
    <div className="not-prose my-4 overflow-hidden rounded-lg bg-group">
      <div className="flex h-11 items-center justify-between pl-3 pr-1 text-ui text-ink-2 md:h-9">
        {codeLanguage(code.className)}
        <CopyButton label className="ml-auto" text={nodeText(code.children).replace(/\n$/, '')} />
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

/** What an agent writes. */
export default function Markdown({ children }: { children: string }) {
  return (
    <div className="chat-text prose max-w-none text-base md:text-sm">
      <ReactMarkdown remarkPlugins={[remarkGfm]} rehypePlugins={[rehypeHighlight]} components={components}>{children}</ReactMarkdown>
    </div>
  );
}
