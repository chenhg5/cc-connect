import type { ReactNode } from 'react';
import { CaretRightIcon } from '@phosphor-icons/react';
import { Button, IconButton } from '@/components/ui';
import CardSelect from './CardSelect';
import Markdown from './Markdown';
import type { ButtonData, ChatMessage } from './messages';

type OnAction = (value: string) => void;

/** `**name** rest`, the only formatting that the rows of a card use. */
function Bold({ text }: { text: string }) {
  return text.split(/(\*\*[^*]+\*\*)/).map((part, i): ReactNode => (
    part.startsWith('**') && part.endsWith('**') && part.length > 4 ? <strong key={i} className="font-medium text-ink">{part.slice(2, -2)}</strong> : part
  ));
}

function Element({ element: el, onAction }: { element: any; onAction: OnAction }) {
  switch (el.type) {
    case 'markdown': return <Markdown>{el.content ?? ''}</Markdown>;
    case 'divider': return <hr className="border-line" />;
    case 'note': return <p className="whitespace-pre-wrap text-ui text-ink-2">{el.text}</p>;
    case 'select': return <div className="max-w-sm"><CardSelect element={el} onAction={onAction} /></div>;
    case 'actions': return (
      <div className="flex flex-wrap gap-2">
        {el.buttons?.map((button: any, i: number) => (
          <Button
            key={i}
            variant={button.btn_type === 'primary' || button.btn_type === 'danger' ? button.btn_type : 'secondary'}
            onClick={() => onAction(button.value)}
          >
            {button.text}
          </Button>
        ))}
      </div>
    );
    case 'list_item': return (
      <div className="flex items-center gap-3 border-b border-line pb-3">
        <p className="min-w-0 flex-1 whitespace-pre-wrap break-words text-ink-2"><Bold text={el.text ?? ''} /></p>
        {/* The symbol says nothing to a screen reader, and it is one that some systems draw as an emoji. */}
        {el.btn_text === '▶' ? (
          <IconButton size="sm" label={/\*\*(.+?)\*\*/.exec(el.text)?.[1] ?? el.btn_text} onClick={() => onAction(el.btn_value)}>
            <CaretRightIcon size={16} />
          </IconButton>
        ) : el.btn_text && (
          <Button size="sm" variant={el.btn_type === 'primary' ? 'primary' : 'secondary'} onClick={() => onAction(el.btn_value)}>{el.btn_text}</Button>
        )}
      </div>
    );
    default: return null;
  }
}

function Choices({ rows, onAction }: { rows: ButtonData[][]; onAction: OnAction }) {
  return rows.map((row, i) => (
    <div key={i} className="flex flex-wrap gap-2">
      {row.map((button, j) => (
        <Button key={j} variant={i + j === 0 ? 'primary' : 'secondary'} onClick={() => onAction(button.data)}>{button.text}</Button>
      ))}
    </div>
  ));
}

/** The content of a message from the agent: text, a card, or a question with buttons. */
export default function AgentContent({ message, onAction, heading = true }: { message: ChatMessage; onAction: OnAction; heading?: boolean }) {
  const { card, content, buttons } = message;
  return (
    <div className="space-y-3 text-base md:text-sm">
      {heading && card?.header?.title && <p className="font-semibold">{card.header.title}</p>}
      {card?.elements?.map((element: any, i: number) => <Element key={i} element={element} onAction={onAction} />)}
      {content && <Markdown>{content}</Markdown>}
      {buttons && <Choices rows={buttons} onAction={onAction} />}
    </div>
  );
}
