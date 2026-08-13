import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import Page from '@/components/Layout/Page';
import ProjectRow from '@/components/ProjectRow';
import RestartDialog from '@/components/RestartDialog';
import { Button, EmptyState, Input, List, LoadError, Loading, Modal, ModalFooter, Select, StaleNotice } from '@/components/ui';
import { useLoad } from '@/hooks/useLoad';
import { listProjects } from '@/api/projects';
import AddPlatform from './AddPlatform';

const AGENT_OPTIONS = [
  { value: 'claudecode', label: 'Claude Code' },
  { value: 'codex', label: 'Codex' },
  { value: 'gemini', label: 'Gemini CLI' },
  { value: 'antigravity', label: 'Antigravity CLI' },
  { value: 'cursor', label: 'Cursor' },
  { value: 'devin', label: 'Devin' },
  { value: 'copilot', label: 'Copilot (GitHub)' },
  { value: 'acp', label: 'ACP (Generic)' },
  { value: 'acp:openclaw', label: 'OpenClaw (ACP)' },
  { value: 'opencode', label: 'OpenCode' },
  { value: 'qoder', label: 'Qoder' },
  { value: 'dsh', label: 'DSH (DeepSeek Harness)' },
  { value: 'reasonix', label: 'Reasonix' },
  { value: 'kimi', label: 'Kimi CLI' },
  { value: 'iflow', label: 'iFlow' },
  { value: 'pi', label: 'Pi' },
  { value: 'tmux', label: 'tmux' },
];

export default function ProjectList() {
  const { t } = useTranslation();
  const { data, error, stale, reload } = useLoad(listProjects);
  const projects = [...(data?.projects || [])].sort((a, b) => a.name.localeCompare(b.name));
  const [adding, setAdding] = useState(false);
  const [restartTitle, setRestartTitle] = useState('');

  return (
    <Page title={t('nav.projects')} subtitle={t('nav.about.projects')} actions={<Button onClick={() => setAdding(true)}>{t('setup.addProject')}</Button>}>
      {stale && <StaleNotice onRetry={reload} />}
      {!data ? (
        error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />
      ) : projects.length === 0 ? (
        <EmptyState title={t('home.noProjects')} hint={t('home.noProjectsHint')} />
      ) : (
        <List>{projects.map((project) => <ProjectRow key={project.name} project={project} />)}</List>
      )}

      {adding && (
        <NewProject
          onClose={() => setAdding(false)}
          onSaved={(how, restartRequired) => {
            setAdding(false);
            if (restartRequired) setRestartTitle(t(how === 'scanned' ? 'setup.completed' : 'setup.restartRequired'));
            else reload();
          }}
        />
      )}
      <RestartDialog
        open={restartTitle !== ''}
        title={restartTitle}
        message={t('setup.restartHint')}
        laterLabel={t('setup.later')}
        onClose={() => {
          setRestartTitle('');
          reload();
        }}
      />
    </Page>
  );
}

/** Asks for the project first and then for its chat app. Both are saved together. */
function NewProject({ onClose, onSaved }: { onClose: () => void; onSaved: (how: 'scanned' | 'entered', restartRequired: boolean) => void }) {
  const { t } = useTranslation();
  const [step, setStep] = useState<'project' | 'app'>('project');
  const [name, setName] = useState('');
  const [workDir, setWorkDir] = useState('');
  const [agentType, setAgentType] = useState('claudecode');

  return (
    <Modal open onClose={onClose} title={t('setup.addProject')}>
      {step === 'project' ? (
        <form noValidate onSubmit={(e) => { e.preventDefault(); if (name && workDir.trim()) setStep('app'); }} className="space-y-4">
          <Input label={t('setup.projectName')} value={name} onChange={(e) => setName(e.target.value.replace(/[^a-zA-Z0-9_-]/g, ''))} placeholder="my-project" autoComplete="off" />
          <Input label={t('setup.workDir')} value={workDir} onChange={(e) => setWorkDir(e.target.value)} placeholder="/path/to/project" autoComplete="off" spellCheck={false} />
          <Select label={t('setup.agentType')} value={agentType} onChange={setAgentType} options={AGENT_OPTIONS} />
          <ModalFooter>
            <Button variant="secondary" onClick={onClose}>{t('common.cancel')}</Button>
            <Button type="submit" disabled={!name || !workDir.trim()}>{t('setup.next')}</Button>
          </ModalFooter>
        </form>
      ) : (
        <AddPlatform project={name} workDir={workDir} agentType={agentType} onBack={() => setStep('project')} onSaved={onSaved} />
      )}
    </Modal>
  );
}
