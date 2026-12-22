import { useTranslation } from 'react-i18next';
import { Loading, Modal } from '@/components/ui';
import AgentContent from './AgentCard';
import { commands } from './commands';
import type { CommandRun } from './useConversation';

interface CommandDialogProps {
  run: CommandRun | null;
  onClose: () => void;
  onAction: (value: string) => void;
}

/** The answer to a command such as /model, which isn't part of the conversation. */
export default function CommandDialog({ run, onClose, onAction }: CommandDialogProps) {
  const { t } = useTranslation();
  const command = commands.find((c) => c.cmd === run?.command);
  return (
    <Modal open={!!run} onClose={onClose} title={run?.answer?.card?.header?.title || (command ? t(command.labelKey) : '')}>
      {run?.answer ? <AgentContent heading={false} key={run.answer.id} message={run.answer} onAction={onAction} /> : <Loading className="py-8" />}
    </Modal>
  );
}
