import { useTranslation } from 'react-i18next';
import { Row } from '@/components/ui';
import type { ProjectSummary } from '@/api/projects';
import { agentName, appName, isChatApp } from '@/lib/names';
import { projectPath } from '@/lib/paths';

/** A project in a list: its agent, the chat apps it is on and how many chats it has. */
export default function ProjectRow({ project }: { project: ProjectSummary }) {
  const { t } = useTranslation();
  const agent = agentName(project.agent_type);
  const apps = (project.platforms || []).filter(isChatApp).map(appName).join(', ');
  return (
    <Row
      to={projectPath(project.name)}
      title={project.name}
      detail={apps ? t('home.agentOnApps', { agent, apps }) : agent}
      meta={t('home.chats', { count: project.sessions_count })}
    />
  );
}
