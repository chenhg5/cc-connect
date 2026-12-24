import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, EmptyState, List, LoadError, Loading, Row, Section, StaleNotice } from '@/components/ui';
import { buttonClass } from '@/components/ui/Button';
import { useLoad } from '@/hooks/useLoad';
import { fetchSkillPresets, listSkills, type ProjectSkills, type SkillPreset } from '@/api/skills';
import { agentName } from '@/lib/names';

const SHOWN = 8;

export default function SkillList() {
  const { t } = useTranslation();
  const local = useLoad(listSkills);
  const suggested = useLoad(fetchSkillPresets);
  const projects = [...(local.data?.projects || [])].sort((a, b) => a.project.localeCompare(b.project));

  return (
    <>
      {local.stale && <StaleNotice onRetry={local.reload} />}
      {!local.data ? (
        local.error === undefined ? <Loading rows={3} /> : <LoadError error={local.error} onRetry={local.reload} />
      ) : projects.length === 0 ? (
        <EmptyState title={t('skills.noSkills')} hint={t('skills.noSkillsHint')} />
      ) : (
        projects.map((project) => <ProjectSection key={project.project} project={project} />)
      )}

      <Section title={t('skills.tab.recommended')}>
        {suggested.stale && <StaleNotice className="mb-3" onRetry={suggested.reload} />}
        {!suggested.data ? (
          suggested.error === undefined
            ? <Loading rows={3} />
            : <LoadError error={suggested.error} hint={t('skills.noPresetsHint')} onRetry={suggested.reload} />
        ) : !suggested.data.skills?.length ? (
          <EmptyState title={t('skills.noPresets')} />
        ) : (
          <List>{suggested.data.skills.map((skill) => <SuggestedRow key={skill.name} skill={skill} />)}</List>
        )}
      </Section>
    </>
  );
}

/** The skills that the agent of a project finds in its folders. */
function ProjectSection({ project }: { project: ProjectSkills }) {
  const { t } = useTranslation();
  const [all, setAll] = useState(false);
  const skills = project.skills || [];
  return (
    <Section title={project.project} count={skills.length} hint={t('skills.foundBy', { agent: agentName(project.agent_type) })}>
      {skills.length === 0 ? (
        <EmptyState title={t('skills.noSkills')} hint={t('skills.noSkillsHint')} />
      ) : (
        <List>
          {(all ? skills : skills.slice(0, SHOWN)).map((skill) => (
            <Row key={skill.name + skill.source} title={skill.display_name || skill.name}>
              {skill.description && <p className="line-clamp-2 text-ui text-ink-2">{skill.description}</p>}
              <p className="truncate text-ui text-ink-3">{skill.source}</p>
            </Row>
          ))}
        </List>
      )}
      {!all && skills.length > SHOWN && (
        <div className="mt-3 flex justify-center">
          <Button variant="secondary" size="sm" onClick={() => setAll(true)}>{t('skills.showAll', { count: skills.length })}</Button>
        </div>
      )}
    </Section>
  );
}

function price(pricing: SkillPreset['pricing'], t: (key: string) => string) {
  if (!pricing) return undefined;
  if (pricing.type !== 'paid') return t(`skills.${pricing.type}`);
  const currency = pricing.currency || 'USD';
  return `${{ CNY: '¥', EUR: '€' }[currency] ?? '$'}${pricing.price ?? 0}`;
}

function SuggestedRow({ skill }: { skill: SkillPreset }) {
  const { t, i18n } = useTranslation();
  const description = (i18n.language.startsWith('zh') && skill.description_zh) || skill.description;
  const name = skill.display_name || skill.name;
  const from = skill.source?.name || skill.source?.provider;
  return (
    <Row
      title={name}
      meta={price(skill.pricing, t)}
      actions={skill.url && (
        <a href={skill.url} target="_blank" rel="noopener noreferrer" aria-label={`${t('skills.download')}: ${name}`} className={buttonClass('secondary', 'sm')}>
          {t('skills.download')}
        </a>
      )}
    >
      {description && <p className="line-clamp-2 text-ui text-ink-2">{description}</p>}
      <p className="truncate text-ui text-ink-3">{[skill.version, skill.author, from !== skill.author && from].filter(Boolean).join(' · ')}</p>
    </Row>
  );
}
