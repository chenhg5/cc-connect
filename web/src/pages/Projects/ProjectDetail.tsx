import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Link, useNavigate, useParams } from 'react-router-dom';
import Page from '@/components/Layout/Page';
import RestartDialog from '@/components/RestartDialog';
import { LoadError, Loading, StaleNotice, Tabs } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';
import { useDraft } from '@/hooks/useDraft';
import { useLoad } from '@/hooks/useLoad';
import { getProject, type ProjectDetail as Project } from '@/api/projects';
import { agentName } from '@/lib/names';
import { chatPath } from '@/lib/paths';
import ProjectHeartbeat from './ProjectHeartbeat';
import ProjectOverview from './ProjectOverview';
import ProjectProviders from './ProjectProviders';
import ProjectSettings, { settingsOf } from './ProjectSettings';
import ProjectWorkspaces, { workspacesOf } from './ProjectWorkspaces';

const TABS = ['overview', 'providers', 'heartbeat', 'workspaces', 'settings'] as const;

/** What has been changed that only works after a restart. */
export type Restart = 'platform' | 'scanned' | 'settings' | 'deleted';

export default function ProjectDetail() {
  const { t } = useTranslation();
  const { name = '' } = useParams();
  const load = useCallback((signal: AbortSignal) => getProject(name, signal), [name]);
  const { data: project, error, stale, reload } = useLoad(load);

  return (
    <Page
      title={name}
      subtitle={project && [agentName(project.agent_type), project.work_dir].filter(Boolean).join(' · ')}
      back="/projects"
      actions={<Link to={chatPath(name)} className={buttonClass('primary', 'md')}>{t('projects.openChat')}</Link>}
    >
      {stale && <StaleNotice onRetry={reload} />}
      {project
        ? <Parts project={project} reload={reload} />
        : error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} />}
    </Page>
  );
}

function Parts({ project, reload }: { project: Project; reload: () => Promise<boolean> }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [tab, setTab] = useState<(typeof TABS)[number]>('overview');
  const [restart, setRestart] = useState<Restart | null>(null);
  // Kept here, so that a look at another tab doesn't lose what has been typed.
  const settings = useDraft(settingsOf(project));
  const workspaces = useDraft(workspacesOf(project));

  return (
    <>
      <Tabs label={project.name} tabs={TABS.map((key) => ({ key, label: t(`projects.tabs.${key}`) }))} value={tab} onChange={setTab} className="space-y-8">
        {tab === 'overview' && <ProjectOverview project={project} onRestart={setRestart} />}
        {tab === 'providers' && <ProjectProviders project={project} reload={reload} />}
        {tab === 'heartbeat' && <ProjectHeartbeat project={project.name} />}
        {tab === 'workspaces' && <ProjectWorkspaces project={project} draft={workspaces} reload={reload} onRestart={setRestart} />}
        {tab === 'settings' && <ProjectSettings project={project} draft={settings} reload={reload} onRestart={setRestart} />}
      </Tabs>
      <RestartDialog
        open={restart !== null}
        title={t(restart === 'scanned' ? 'setup.completed' : 'setup.restartRequired')}
        message={t(restart === 'deleted' ? 'setup.restartAfterDelete' : restart === 'settings' ? 'setup.restartAfterSave' : 'setup.restartHint')}
        laterLabel={t('setup.later')}
        onClose={() => {
          setRestart(null);
          if (restart === 'deleted') navigate('/projects');
          else reload();
        }}
      />
    </>
  );
}
