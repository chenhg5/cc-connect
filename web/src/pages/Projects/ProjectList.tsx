import { useEffect, useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { Link, useNavigate } from 'react-router-dom';
import {
  ArrowRightIcon,
  DeviceMobileIcon,
  FolderIcon,
  HeartbeatIcon,
  PlusIcon,
  SlidersHorizontalIcon,
} from '@phosphor-icons/react';
import { Card, Badge, Button, Input, Modal, ModalFooter, EmptyState, LoadError, Loading, Select } from '@/components/ui';
import { listProjects, type ProjectSummary } from '@/api/projects';
import PlatformSetupQR from './PlatformSetupQR';
import PlatformManualForm from './PlatformManualForm';
import RestartDialog from '@/components/RestartDialog';
import { platformMeta } from '@/lib/platformMeta';

const AGENT_OPTIONS = [
  { key: 'claudecode', label: 'Claude Code' },
  { key: 'codex', label: 'Codex' },
  { key: 'gemini', label: 'Gemini CLI' },
  { key: 'antigravity', label: 'Antigravity CLI' },
  { key: 'cursor', label: 'Cursor' },
  { key: 'devin', label: 'Devin' },
  { key: 'copilot', label: 'Copilot (GitHub)' },
  { key: 'acp', label: 'ACP (Generic)' },
  { key: 'acp:openclaw', label: 'OpenClaw (ACP)' },
  { key: 'opencode', label: 'OpenCode' },
  { key: 'qoder', label: 'Qoder' },
];

const PLATFORM_OPTIONS: { key: string; label: string; qr?: boolean }[] = [
  { key: 'feishu', label: 'Feishu / Lark', qr: true },
  { key: 'weixin', label: 'WeChat', qr: true },
  { key: 'telegram', label: 'Telegram' },
  { key: 'discord', label: 'Discord' },
  { key: 'slack', label: 'Slack' },
  { key: 'dingtalk', label: 'DingTalk' },
  { key: 'wecom', label: 'WeChat Work' },
  { key: 'qq', label: 'QQ (OneBot)' },
  { key: 'qqbot', label: 'QQ Bot (Official)' },
  { key: 'yuanbao', label: 'Yuanbao' },
  { key: 'line', label: 'LINE' },
  { key: 'weibo', label: 'Weibo (微博)' },
  { key: 'tuitui', label: 'TuiTui (推推)' },
  { key: 'cloud_web', label: 'Cloud Web (自建 IM)' },
];

export default function ProjectList() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [projects, setProjects] = useState<ProjectSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [restartTitle, setRestartTitle] = useState('');

  // Add project wizard state
  const [showWizard, setShowWizard] = useState(false);
  const [wizStep, setWizStep] = useState<'name' | 'platform' | 'qr' | 'form' | 'done'>('name');
  const [newProjName, setNewProjName] = useState('');
  const [newWorkDir, setNewWorkDir] = useState('');
  const [newAgentType, setNewAgentType] = useState('claudecode');
  const [selectedPlat, setSelectedPlat] = useState('');

  const fetch = useCallback(async () => {
    try {
      setLoading(true);
      const data = await listProjects();
      setProjects(data.projects || []);
      setLoadError(null);
    } catch (e) {
      setLoadError(e);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetch();
    const handler = () => fetch();
    window.addEventListener('cc:refresh', handler);
    return () => window.removeEventListener('cc:refresh', handler);
  }, [fetch]);

  const openWizard = () => {
    setShowWizard(true);
    setWizStep('name');
    setNewProjName('');
    setNewWorkDir('');
    setNewAgentType('claudecode');
    setSelectedPlat('');
  };

  const isQRPlatform = (type: string) => type === 'feishu' || type === 'lark' || type === 'weixin';

  const handlePlatformSelect = (key: string) => {
    setSelectedPlat(key);
    if (isQRPlatform(key)) {
      setWizStep('qr');
    } else if (platformMeta[key]) {
      setWizStep('form');
    } else {
      setWizStep('done');
    }
  };

  const handleQRComplete = () => {
    setShowWizard(false);
    setRestartTitle(t('setup.completed'));
  };

  const handleManualDone = async () => {
    // For non-QR platforms, use feishu EnsureProject to create the project skeleton,
    // then the user configures platform details from the project detail page.
    // We use the feishu save endpoint with empty credentials just to create the project.
    // Actually, let's guide the user to the project detail page to configure.
    setShowWizard(false);
    fetch();
    navigate(`/projects/${newProjName}`);
  };

  if (loading && projects.length === 0) {
    return <Loading />;
  }

  return (
    <div className="animate-fade-in space-y-4 ">
      {/* Header */}
      <div className="flex items-center justify-between">
        <h2 className="text-lg font-bold text-gray-900 dark:text-white">{t('projects.title')}</h2>
        <Button size="sm" onClick={openWizard}>
          <PlusIcon size={16} /> {t('setup.addProject', 'Add project')}
        </Button>
      </div>

      {loadError ? (
        <LoadError error={loadError} onRetry={fetch} />
      ) : projects.length === 0 ? (
        <EmptyState message={t('projects.noProjects')} icon={FolderIcon} />
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 xl:grid-cols-3 gap-4">
          {projects.map((p) => (
            <Link key={p.name} to={`/projects/${p.name}`}>
              <Card hover className="h-full flex flex-col">
                <div className="flex items-start justify-between mb-3">
                  <div className="flex items-center gap-2">
                    <FolderIcon size={18} className="text-gray-400" />
                    <h3 className="font-semibold text-gray-900 dark:text-white">{p.name}</h3>
                  </div>
                  <ArrowRightIcon size={16} className="text-ink-3" />
                </div>
                <div className="flex flex-wrap gap-1.5 mb-3">
                  <Badge variant="info">{p.agent_type}</Badge>
                  {p.platforms?.slice(0, 3).map((pl) => <Badge key={pl}>{pl}</Badge>)}
                  {(p.platforms?.length ?? 0) > 3 && (
                    <Badge>+{p.platforms!.length - 3}</Badge>
                  )}
                </div>
                <div className="flex items-center justify-between text-xs text-gray-500 dark:text-gray-400 mt-auto pt-3 border-t border-gray-100 dark:border-gray-800">
                  <span>{p.sessions_count} {t('nav.sessions').toLowerCase()}</span>
                  {p.heartbeat_enabled && (
                    <span className="flex items-center gap-1 text-emerald-500"><HeartbeatIcon size={16} /> {t('heartbeat.title')}</span>
                  )}
                </div>
              </Card>
            </Link>
          ))}
        </div>
      )}

      {/* Add Project Wizard Modal */}
      <Modal
        open={showWizard}
        onClose={() => setShowWizard(false)}
        title={t('setup.addProject', 'Add project')}
      >
        {wizStep === 'name' && (
          <form noValidate onSubmit={(e) => { e.preventDefault(); setWizStep('platform'); }} className="space-y-4">
            <Input
              label={t('setup.projectName', 'Project name')}
              value={newProjName}
              onChange={(e) => setNewProjName(e.target.value.replace(/[^a-zA-Z0-9_-]/g, ''))}
              placeholder="my-project"
            />
            <Input
              label={t('setup.workDir', 'Working directory')}
              value={newWorkDir}
              onChange={(e) => setNewWorkDir(e.target.value)}
              placeholder="/path/to/project"
            />
            <Select
              label={t('setup.agentType', 'Agent type')}
              value={newAgentType}
              onChange={setNewAgentType}
              options={AGENT_OPTIONS.map(a => ({ value: a.key, label: a.label }))}
            />
            <ModalFooter>
              <Button variant="secondary" onClick={() => setShowWizard(false)}>{t('common.cancel')}</Button>
              <Button type="submit" disabled={!newProjName.trim() || !newWorkDir.trim()}>
                {t('setup.next', 'Next')}
              </Button>
            </ModalFooter>
          </form>
        )}

        {wizStep === 'platform' && (
          <div className="space-y-3">
            <p className="text-sm text-gray-500 dark:text-gray-400 mb-2">
              {t('setup.choosePlatform', 'Choose a platform to connect:')}
            </p>
            <div className="grid grid-cols-2 gap-2">
              {PLATFORM_OPTIONS.map(({ key, label, qr }) => (
                <button
                  key={key}
                  onClick={() => handlePlatformSelect(key)}
                  className="flex items-center gap-2.5 p-3 rounded-xl border border-gray-200 dark:border-gray-700 hover:border-accent/50 hover:bg-accent/5 transition-all text-left"
                >
                  <div className="w-9 h-9 rounded-lg bg-hover text-ink-2 flex items-center justify-center shrink-0">
                    {qr ? <DeviceMobileIcon size={16} /> : <SlidersHorizontalIcon size={16} />}
                  </div>
                  <div className="min-w-0">
                    <div className="text-sm font-medium text-gray-900 dark:text-white truncate">{label}</div>
                    <div className="text-xs text-gray-400">
                      {qr ? t('setup.scanToConnect', 'Scan QR code') : t('setup.manualSetup', 'Manual setup')}
                    </div>
                  </div>
                </button>
              ))}
            </div>
            <ModalFooter>
              <Button variant="secondary" onClick={() => setWizStep('name')}>{t('common.back')}</Button>
            </ModalFooter>
          </div>
        )}

        {wizStep === 'qr' && isQRPlatform(selectedPlat) && (
          <PlatformSetupQR
            platformType={selectedPlat as 'feishu' | 'weixin'}
            projectName={newProjName}
            workDir={newWorkDir}
            agentType={newAgentType}
            onComplete={handleQRComplete}
            onCancel={() => setWizStep('platform')}
          />
        )}

        {wizStep === 'form' && platformMeta[selectedPlat] && (
          <PlatformManualForm
            platformType={selectedPlat}
            projectName={newProjName}
            workDir={newWorkDir}
            agentType={newAgentType}
            onComplete={(restartRequired) => {
              setShowWizard(false);
              if (restartRequired) setRestartTitle(t('setup.restartRequired'));
              else fetch();
            }}
            onCancel={() => setWizStep('platform')}
          />
        )}

        {wizStep === 'done' && !isQRPlatform(selectedPlat) && (
          <div className="space-y-4 py-4 text-center">
            <SlidersHorizontalIcon size={22} className="mx-auto text-gray-400" />
            <p className="text-sm text-gray-600 dark:text-gray-400">
              {t('setup.manualHint', 'For {{platform}}, please configure credentials in config.toml or via the project detail page after creating the project.', { platform: PLATFORM_OPTIONS.find(o => o.key === selectedPlat)?.label || selectedPlat })}
            </p>
            <div className="flex justify-center gap-2">
              <Button variant="secondary" onClick={() => setWizStep('platform')}>{t('common.back')}</Button>
            </div>
          </div>
        )}
      </Modal>

      <RestartDialog
        open={restartTitle !== ''}
        title={restartTitle}
        message={t('setup.restartHint')}
        laterLabel={t('setup.later')}
        onClose={() => {
          setRestartTitle('');
          fetch();
        }}
      />
    </div>
  );
}
