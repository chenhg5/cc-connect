import { useEffect, useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { useParams, Link, useNavigate } from 'react-router-dom';
import {
  ArrowLeftIcon,
  ArrowSquareOutIcon,
  CheckIcon,
  ClockIcon,
  FolderIcon,
  GearSixIcon,
  HeartbeatIcon,
  LightningIcon,
  LinkSimpleIcon,
  PauseIcon,
  PlayIcon,
  PlugIcon,
  PlusIcon,
  StackIcon,
  TrashIcon,
  TreeStructureIcon,
  XIcon,
} from '@phosphor-icons/react';
import { Card, Badge, Button, ConfirmDialog, Input, Select, Modal, ModalFooter, EmptyState, ErrorNotice, LoadError, Loading, SwitchField } from '@/components/ui';
import {
  getProject, updateProject, deleteProject, listAgentTypes,
  listWorkspaces, bindWorkspace, unbindWorkspace,
  type ProjectDetail as ProjectDetailType, type WorkspaceBinding,
} from '@/api/projects';
import { listProviders, addProvider, removeProvider, activateProvider, type Provider, listGlobalProviders, type GlobalProvider, saveProviderRefs } from '@/api/providers';
import { getHeartbeat, pauseHeartbeat, resumeHeartbeat, triggerHeartbeat, setHeartbeatInterval, type HeartbeatStatus } from '@/api/heartbeat';
import { formatTime, cn } from '@/lib/utils';
import PlatformSetupQR from './PlatformSetupQR';
import PlatformManualForm from './PlatformManualForm';
import RestartDialog from '@/components/RestartDialog';
import { platformMeta } from '@/lib/platformMeta';
import { attempt, toast, toastError } from '@/store/toast';

const PLATFORM_OPTIONS: { key: string; label: string; abbr: string; qr?: boolean }[] = [
  { key: 'feishu', label: 'Feishu / Lark', abbr: 'FS', qr: true },
  { key: 'weixin', label: 'WeChat', abbr: 'WX', qr: true },
  { key: 'telegram', label: 'Telegram', abbr: 'TG' },
  { key: 'discord', label: 'Discord', abbr: 'DC' },
  { key: 'slack', label: 'Slack', abbr: 'SK' },
  { key: 'dingtalk', label: 'DingTalk', abbr: 'DT' },
  { key: 'wecom', label: 'WeChat Work', abbr: 'WC' },
  { key: 'qq', label: 'QQ (OneBot)', abbr: 'QQ' },
  { key: 'qqbot', label: 'QQ Bot (Official)', abbr: 'QB' },
  { key: 'yuanbao', label: 'Yuanbao', abbr: 'YB' },
  { key: 'line', label: 'LINE', abbr: 'LN' },
  { key: 'weibo', label: 'Weibo (微博)', abbr: 'WB' },
  { key: 'tuitui', label: 'TuiTui (推推)', abbr: 'TT' },
  { key: 'cloud_web', label: 'Cloud Web (自建 IM)', abbr: 'CW' },
];

// Permission mode options per agent type. The values must match the keys
// emitted by each agent's `normalizeMode` / `PermissionModes` so that
// "save" round-trips correctly. See:
//   claudecode: agent/claudecode/claudecode.go:818  (PermissionModes)
//   codex:      agent/codex/codex.go:129            (normalizeMode)
const CLAUDECODE_MODE_OPTIONS: { value: string; label: string }[] = [
  { value: 'default', label: 'default' },
  { value: 'acceptEdits', label: 'acceptEdits (edit)' },
  { value: 'plan', label: 'plan' },
  { value: 'bypassPermissions', label: 'bypassPermissions (yolo)' },
  { value: 'dontAsk', label: 'dontAsk' },
];
const CODEX_MODE_OPTIONS: { value: string; label: string }[] = [
  { value: 'suggest', label: 'suggest (default)' },
  { value: 'auto-edit', label: 'auto-edit' },
  { value: 'full-auto', label: 'full-auto' },
  { value: 'yolo', label: 'yolo (bypass)' },
];
const MODE_OPTIONS_BY_AGENT: Record<string, { value: string; label: string }[]> = {
  claudecode: CLAUDECODE_MODE_OPTIONS,
  codex: CODEX_MODE_OPTIONS,
};

const isQRPlatform = (type: string) => type === 'feishu' || type === 'lark' || type === 'weixin';

type Tab = 'overview' | 'providers' | 'heartbeat' | 'workspaces' | 'settings';

export default function ProjectDetail() {
  const { t } = useTranslation();
  const { name } = useParams<{ name: string }>();
  const [tab, setTab] = useState<Tab>('overview');
  const [project, setProject] = useState<ProjectDetailType | null>(null);
  const [providers, setProviders] = useState<Provider[]>([]);
  const [activeProvider, setActiveProvider] = useState('');
  const [heartbeat, setHeartbeatState] = useState<HeartbeatStatus | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<unknown>(null);

  // Settings form
  const [language, setLanguage] = useState('');
  const [adminFrom, setAdminFrom] = useState('');
  const [disabledCmds, setDisabledCmds] = useState('');
  const [workDir, setWorkDir] = useState('');
  const [agentMode, setAgentMode] = useState('');
  const [showCtxIndicator, setShowCtxIndicator] = useState(true);
  const [showWorkdirIndicator, setShowWorkdirIndicator] = useState(true);
  const [replyFooter, setReplyFooter] = useState(true);
  const [injectSender, setInjectSender] = useState(false);
  const [platformAllowFrom, setPlatformAllowFrom] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);

  // Workspace mode (multi-workspace) settings
  const [workspaceMode, setWorkspaceMode] = useState('');
  const [workspaceBaseDir, setWorkspaceBaseDir] = useState('');
  const [baseDirMissing, setBaseDirMissing] = useState(false);
  const [savingWorkspaceMode, setSavingWorkspaceMode] = useState(false);
  const [workspaceBindings, setWorkspaceBindings] = useState<WorkspaceBinding[]>([]);
  const [workspaceSuggestions, setWorkspaceSuggestions] = useState<string[]>([]);
  const [loadingWorkspaces, setLoadingWorkspaces] = useState(false);
  const [newBindingChannelKey, setNewBindingChannelKey] = useState('');
  const [newBindingChannelName, setNewBindingChannelName] = useState('');
  const [newBindingPath, setNewBindingPath] = useState('');
  const [bindingWorkspace, setBindingWorkspace] = useState(false);

  // Agent type
  const [agentTypes, setAgentTypes] = useState<string[]>([]);
  const [selectedAgentType, setSelectedAgentType] = useState('');

  // Global providers & refs
  const [globalProviders, setGlobalProviders] = useState<GlobalProvider[]>([]);
  const [providerRefs, setProviderRefs] = useState<string[]>([]);
  const [savingRefs, setSavingRefs] = useState(false);

  // Add provider modal
  const [showAddProvider, setShowAddProvider] = useState(false);
  const [addMode, setAddMode] = useState<'pick' | 'custom'>('pick');
  const [newProvider, setNewProvider] = useState({ name: '', api_key: '', base_url: '', model: '' });

  const [providerError, setProviderError] = useState<unknown>(null);

  // Interval modal
  const [showInterval, setShowInterval] = useState(false);
  const [newInterval, setNewInterval] = useState('30');
  const [intervalError, setIntervalError] = useState<unknown>(null);

  // Add platform
  const [showAddPlatform, setShowAddPlatform] = useState(false);
  const [addPlatType, setAddPlatType] = useState('');
  // What has been changed that only works after a restart.
  const [restart, setRestart] = useState<'platform' | 'scanned' | 'settings' | 'deleted' | null>(null);

  // Delete project
  const navigate = useNavigate();
  const [showDeleteConfirm, setShowDeleteConfirm] = useState(false);

  // The provider to be removed
  const [removing, setRemoving] = useState('');

  // Permission mode options track the *effective* agent type: a freshly-picked
  // type overrides the saved one so the dropdown matches what would be saved.
  // Unknown agent types fall back to ClaudeCode (matches the previous hardcoded
  // behavior) so this change is non-breaking for other agents.
  const effectiveAgentType = selectedAgentType || project?.agent_type || '';
  const modeOptions = MODE_OPTIONS_BY_AGENT[effectiveAgentType] || CLAUDECODE_MODE_OPTIONS;

  const handleDeleteProject = async () => {
    const res = await deleteProject(name!);
    // Both at once, so that the second dialog never opens on top of the first.
    setShowDeleteConfirm(false);
    if (res.restart_required) setRestart('deleted');
    else navigate('/projects');
  };

  const fetchAll = useCallback(async () => {
    if (!name) return;
    try {
      setLoading(true);
      const [proj, provs, hb, gp, at] = await Promise.allSettled([
        getProject(name),
        listProviders(name),
        getHeartbeat(name),
        listGlobalProviders(),
        listAgentTypes(),
      ]);
      setLoadError(proj.status === 'rejected' ? proj.reason : null);
      if (proj.status === 'fulfilled') {
        setProject(proj.value);
        setLanguage(proj.value.settings?.language || '');
        setAdminFrom(proj.value.settings?.admin_from || '');
        setDisabledCmds(proj.value.settings?.disabled_commands?.join(', ') || '');
        setWorkDir(proj.value.work_dir || '');
        setAgentMode(proj.value.agent_mode || 'default');
        setSelectedAgentType(proj.value.agent_type || '');
        setShowCtxIndicator(proj.value.show_context_indicator !== false);
        setShowWorkdirIndicator(proj.value.show_workdir_indicator !== false);
        setReplyFooter(proj.value.reply_footer !== false);
        setInjectSender(proj.value.inject_sender === true);
        setProviderRefs(proj.value.provider_refs || []);
        setWorkspaceMode(proj.value.workspace_mode || '');
        setWorkspaceBaseDir(proj.value.workspace_base_dir || '');
        const afMap: Record<string, string> = {};
        proj.value.platform_configs?.forEach(pc => {
          if (pc.allow_from !== undefined) afMap[pc.type] = pc.allow_from;
        });
        setPlatformAllowFrom(afMap);
      }
      if (provs.status === 'fulfilled') {
        setProviders(provs.value.providers || []);
        setActiveProvider(provs.value.active_provider || '');
      }
      if (hb.status === 'fulfilled') {
        const hbVal = hb.value;
        setHeartbeatState(hbVal?.enabled ? hbVal : null);
      }
      if (gp.status === 'fulfilled') {
        setGlobalProviders(gp.value.providers || []);
      }
      if (at.status === 'fulfilled') {
        setAgentTypes((at.value.agents || []).sort());
      }
    } finally {
      setLoading(false);
    }
  }, [name]);

  useEffect(() => {
    fetchAll();
    const handler = () => fetchAll();
    window.addEventListener('cc:refresh', handler);
    return () => window.removeEventListener('cc:refresh', handler);
  }, [fetchAll]);

  const fetchWorkspaces = useCallback(async () => {
    if (!name) return;
    setLoadingWorkspaces(true);
    try {
      const res = await listWorkspaces(name);
      setWorkspaceBindings(res.bindings || []);
      setWorkspaceSuggestions(res.suggestions || []);
    } catch {
      setWorkspaceBindings([]);
      setWorkspaceSuggestions([]);
    } finally {
      setLoadingWorkspaces(false);
    }
  }, [name]);

  useEffect(() => {
    if (tab === 'workspaces' && workspaceMode === 'multi-workspace') {
      fetchWorkspaces();
    }
  }, [tab, workspaceMode, fetchWorkspaces]);

  const handleSaveSettings = async () => {
    if (!name) return;
    setSaving(true);
    try {
      const agentTypeChanged = project && selectedAgentType !== project.agent_type;
      const res = await updateProject(name, {
        language,
        admin_from: adminFrom,
        disabled_commands: disabledCmds.split(',').map(s => s.trim()).filter(Boolean),
        work_dir: workDir,
        mode: agentMode,
        ...(agentTypeChanged ? { agent_type: selectedAgentType } : {}),
        show_context_indicator: showCtxIndicator,
        show_workdir_indicator: showWorkdirIndicator,
        reply_footer: replyFooter,
        inject_sender: injectSender,
        platform_allow_from: platformAllowFrom,
      });
      if (res && (res as any).restart_required) {
        setRestart('settings');
        return;
      }
      toast(t('common.saved'));
      await fetchAll();
    } catch (e) {
      toastError(t('errors.save'), e);
    } finally {
      setSaving(false);
    }
  };

  const handleSaveWorkspaceMode = async () => {
    if (!name) return;
    const enabling = workspaceMode === 'multi-workspace';
    if (enabling && !workspaceBaseDir.trim()) {
      setBaseDirMissing(true);
      return;
    }
    setSavingWorkspaceMode(true);
    try {
      const res: any = await updateProject(name, {
        workspace_mode: workspaceMode,
        workspace_base_dir: workspaceBaseDir,
      });
      if (res && res.restart_required) setRestart('settings');
      else toast(t('common.saved'));
      await fetchAll();
    } catch (e) {
      toastError(t('errors.save'), e);
    } finally {
      setSavingWorkspaceMode(false);
    }
  };

  const handleBindWorkspace = async () => {
    if (!name || !newBindingChannelKey.trim() || !newBindingPath.trim()) return;
    setBindingWorkspace(true);
    try {
      await bindWorkspace(name, {
        channel_key: newBindingChannelKey.trim(),
        channel_name: newBindingChannelName.trim() || undefined,
        workspace: newBindingPath.trim(),
      });
      setNewBindingChannelKey('');
      setNewBindingChannelName('');
      setNewBindingPath('');
      await fetchWorkspaces();
    } catch (e) {
      toastError(t('errors.save'), e);
    } finally {
      setBindingWorkspace(false);
    }
  };

  const handleUnbindWorkspace = async (channelKey: string) => {
    if (!name) return;
    if (await attempt(() => unbindWorkspace(name, channelKey), t('errors.delete'))) await fetchWorkspaces();
  };

  /** For the buttons that change one thing: the page shows the new state, or a message says it didn't work. */
  const act = async (action: () => Promise<unknown>) => {
    if (await attempt(action, t('errors.action'))) await fetchAll();
  };

  /** Links or unlinks global providers. */
  const saveRefs = async (next: string[], onError: (e: unknown) => void) => {
    setSavingRefs(true);
    try {
      await saveProviderRefs(name!, next);
      setShowAddProvider(false);
      await fetchAll();
    } catch (e) {
      onError(e);
    } finally {
      setSavingRefs(false);
    }
  };

  const handleAddProvider = async () => {
    if (!name || !newProvider.name) return;
    setProviderError(null);
    try {
      await addProvider(name, newProvider);
    } catch (e) {
      setProviderError(e);
      return;
    }
    setShowAddProvider(false);
    setNewProvider({ name: '', api_key: '', base_url: '', model: '' });
    fetchAll();
  };

  const handleSetInterval = async () => {
    if (!name) return;
    const minutes = parseInt(newInterval, 10);
    setIntervalError(null);
    try {
      await setHeartbeatInterval(name, minutes);
    } catch (e) {
      setIntervalError(e);
      return;
    }
    setShowInterval(false);
    fetchAll();
  };

  const tabs: { key: Tab; icon: React.ElementType }[] = [
    { key: 'overview', icon: StackIcon },
    { key: 'providers', icon: LightningIcon },
    { key: 'heartbeat', icon: HeartbeatIcon },
    { key: 'workspaces', icon: TreeStructureIcon },
    { key: 'settings', icon: GearSixIcon },
  ];

  if (loading && !project) {
    return <Loading />;
  }

  return (
    <div className="space-y-6 animate-fade-in ">
      {/* Back + title */}
      <div className="flex items-center gap-3">
        <Link to="/projects" aria-label={t('common.back')} className="p-2 rounded-lg hover:bg-gray-100 dark:hover:bg-gray-800 transition-colors">
          <ArrowLeftIcon size={18} className="text-gray-400" />
        </Link>
        <h2 className="text-xl font-bold text-gray-900 dark:text-white">{name}</h2>
        {project && <Badge variant="info">{project.agent_type}</Badge>}
      </div>

      {/* Tabs */}
      <div className="flex gap-2">
        {tabs.map(({ key, icon: Icon }) => (
          <button
            key={key}
            onClick={() => setTab(key)}
            className={cn(
              'flex items-center gap-2 px-4 py-2 rounded-lg text-sm font-medium transition-all',
              tab === key
                ? 'bg-gray-900 dark:bg-gray-700 text-white shadow-md'
                : 'bg-gray-100 dark:bg-gray-800 text-gray-500 dark:text-gray-400 hover:bg-gray-200 dark:hover:bg-gray-700'
            )}
          >
            <Icon size={16} />
            {t(`projects.tabs.${key}`)}
          </button>
        ))}
      </div>

      {/* Tab content */}
      {!project && loadError !== null && <LoadError error={loadError} onRetry={fetchAll} />}
      {tab === 'overview' && project && (
        <div className="space-y-4">
          <Card>
            <div className="flex items-center justify-between mb-3">
              <h3 className="text-sm font-semibold text-gray-900 dark:text-white">{t('projects.platforms')}</h3>
              <Button size="sm" onClick={() => { setShowAddPlatform(true); setAddPlatType(''); }}>
                <PlusIcon size={16} /> {t('setup.addPlatform', 'Add platform')}
              </Button>
            </div>
            <div className="flex flex-wrap gap-2">
              {project.platforms?.map((p) => (
                <Badge key={p.type} variant={p.connected ? 'success' : 'danger'}>
                  <PlugIcon size={16} className="mr-1" /> {p.type} {p.connected
                    ? <CheckIcon size={16} className="ml-1" />
                    : <XIcon size={16} className="ml-1" />}
                  <span className="sr-only">{t(p.connected ? 'sessions.bridgeConnected' : 'sessions.bridgeDisconnected')}</span>
                </Badge>
              ))}
            </div>
          </Card>
          <Card>
            <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-3">{t('sessions.title')}</h3>
            <p className="text-sm text-gray-500 dark:text-gray-400">
              {project.sessions_count} {t('nav.sessions').toLowerCase()}
            </p>
            {project.active_session_keys?.length > 0 && (
              <div className="mt-2 flex flex-wrap gap-1">
                {project.active_session_keys.map((k) => (
                  <Badge key={k} variant="default">{k}</Badge>
                ))}
              </div>
            )}
          </Card>
        </div>
      )}

      {tab === 'providers' && (() => {
        const globalNames = new Set(globalProviders.map(g => g.name));
        const isGlobal = (pName: string) => globalNames.has(pName) && providerRefs.includes(pName);
        const currentAgentType = project?.agent_type || selectedAgentType || '';
        const unlinkedGlobals = globalProviders.filter(g =>
          !providerRefs.includes(g.name) &&
          (!g.agent_types?.length || g.agent_types.includes(currentAgentType))
        );
        return (
        <div className="space-y-4">
          {/* Header */}
          <div className="flex justify-between items-center">
            <h3 className="text-sm font-semibold text-gray-900 dark:text-white">{t('providers.title')}</h3>
            <Button size="sm" onClick={() => { setAddMode('pick'); setShowAddProvider(true); }}><PlusIcon size={16} /> {t('providers.add')}</Button>
          </div>

          {/* Unified provider list */}
          {providers.length === 0 ? (
            <Card>
              <div className="py-6 text-center">
                <PlugIcon size={22} className="mx-auto text-ink-3 mb-2" />
                <p className="text-sm text-gray-500 dark:text-gray-400">{t('providers.emptyProject', 'No providers configured for this project.')}</p>
                <p className="text-xs text-gray-400 dark:text-gray-500 mt-1">{t('providers.emptyProjectHint', 'Link a global provider or add a custom one.')}</p>
              </div>
            </Card>
          ) : (
            <div className="space-y-2">
              {providers.map((p) => (
                <div
                  key={p.name}
                  className={cn(
                    'flex items-center justify-between px-4 py-3 rounded-xl border transition-all',
                    p.active
                      ? 'border-emerald-200 dark:border-emerald-500/20 bg-emerald-50/50 dark:bg-emerald-900/10'
                      : 'border-gray-200 dark:border-gray-700/60 bg-white dark:bg-gray-800/40',
                  )}
                >
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-2">
                      <span className="text-sm font-medium text-gray-900 dark:text-white">{p.name}</span>
                      {p.active && <Badge variant="success">{t('providers.active')}</Badge>}
                      {isGlobal(p.name) && (
                        <Link to="/providers" className="inline-flex items-center gap-0.5 text-xs text-gray-400 hover:text-accent transition-colors">
                          <LinkSimpleIcon size={16} /> {t('providers.global', 'global')}
                        </Link>
                      )}
                    </div>
                    <p className="text-xs text-gray-500 dark:text-gray-400 mt-0.5 truncate">
                      {p.model}{p.base_url ? ` · ${p.base_url}` : ''}
                    </p>
                  </div>
                  <div className="flex items-center gap-1.5 shrink-0 ml-3">
                    {!p.active && (
                      <Button size="sm" variant="ghost" onClick={() => act(() => activateProvider(name!, p.name))}>
                        <LightningIcon size={16} /> {t('providers.activate')}
                      </Button>
                    )}
                    {!p.active && (
                      isGlobal(p.name) ? (
                        <Button
                          size="sm"
                          variant="ghost"
                          className="text-gray-400 hover:text-red-500"
                          aria-label={`${t('providers.remove')}: ${p.name}`}
                          onClick={() => saveRefs(providerRefs.filter(r => r !== p.name), e => toastError(t('errors.save'), e))}
                        >
                          <TrashIcon size={16} />
                        </Button>
                      ) : (
                        <Button size="sm" variant="ghost" className="text-gray-400 hover:text-red-500" aria-label={`${t('providers.remove')}: ${p.name}`} onClick={() => setRemoving(p.name)}>
                          <TrashIcon size={16} />
                        </Button>
                      )
                    )}
                  </div>
                </div>
              ))}
            </div>
          )}

          {/* Add Provider Modal */}
          <Modal open={showAddProvider} onClose={() => setShowAddProvider(false)} title={t('providers.add')}>
            <div className="space-y-4">
              {/* Toggle */}
              <div className="flex rounded-lg bg-gray-100 dark:bg-gray-800 p-0.5">
                <button
                  className={cn('flex-1 px-3 py-1.5 rounded-md text-xs font-medium transition-all', addMode === 'pick' ? 'bg-white dark:bg-gray-700 text-gray-900 dark:text-white shadow-sm' : 'text-gray-500')}
                  onClick={() => setAddMode('pick')}
                >{t('providers.linkGlobal', 'Link global')}</button>
                <button
                  className={cn('flex-1 px-3 py-1.5 rounded-md text-xs font-medium transition-all', addMode === 'custom' ? 'bg-white dark:bg-gray-700 text-gray-900 dark:text-white shadow-sm' : 'text-gray-500')}
                  onClick={() => setAddMode('custom')}
                >{t('providers.addCustom', 'Add custom')}</button>
              </div>

              {addMode === 'pick' ? (
                unlinkedGlobals.length === 0 ? (
                  <div className="py-4 text-center">
                    <p className="text-sm text-gray-500 dark:text-gray-400">{t('providers.allLinked', 'All global providers are already linked.')}</p>
                    <Link to="/providers" className="inline-flex items-center gap-1 mt-2 text-xs text-accent hover:underline">
                      {t('providers.manageGlobal', 'Manage global providers')} <ArrowSquareOutIcon size={16} />
                    </Link>
                  </div>
                ) : (
                  <div className="space-y-1.5">
                    {unlinkedGlobals.map(gp => (
                      <button
                        key={gp.name}
                        className="flex items-center justify-between w-full px-3 py-2.5 rounded-lg border border-gray-200 dark:border-gray-700 hover:border-accent/40 hover:bg-accent/5 transition-all text-left"
                        disabled={savingRefs}
                        onClick={() => { setProviderError(null); saveRefs([...providerRefs, gp.name], setProviderError); }}
                      >
                        <div className="min-w-0">
                          <div className="text-sm font-medium text-gray-900 dark:text-white">{gp.name}</div>
                          <div className="text-xs text-gray-500 dark:text-gray-400 truncate">{gp.model}{gp.base_url ? ` · ${gp.base_url}` : ''}</div>
                        </div>
                        <PlusIcon size={16} className="shrink-0 text-gray-400" />
                      </button>
                    ))}
                    {providerError !== null && <ErrorNotice title={t('errors.save')} error={providerError} className="pt-2" />}
                  </div>
                )
              ) : (
                <form noValidate onSubmit={(e) => { e.preventDefault(); handleAddProvider(); }} className="space-y-4">
                  <Input label={t('providers.name')} value={newProvider.name} onChange={(e) => setNewProvider({...newProvider, name: e.target.value})} />
                  <Input label="API Key" type="password" value={newProvider.api_key} onChange={(e) => setNewProvider({...newProvider, api_key: e.target.value})} />
                  <Input label={t('providers.baseUrl')} value={newProvider.base_url} onChange={(e) => setNewProvider({...newProvider, base_url: e.target.value})} placeholder="https://api.example.com" />
                  <Input label={t('providers.model')} value={newProvider.model} onChange={(e) => setNewProvider({...newProvider, model: e.target.value})} />
                  {providerError !== null && <ErrorNotice title={t('errors.save')} error={providerError} />}
                  <ModalFooter>
                    <Button variant="secondary" onClick={() => setShowAddProvider(false)}>{t('common.cancel')}</Button>
                    <Button type="submit" disabled={!newProvider.name.trim()}>{t('providers.add')}</Button>
                  </ModalFooter>
                </form>
              )}
            </div>
          </Modal>
        </div>
        );
      })()}

      {tab === 'heartbeat' && (
        <div className="space-y-4">
          {!heartbeat ? (
            <EmptyState message={t('heartbeat.notEnabled', 'Heartbeat is not configured for this project. Add [heartbeat] section in config.toml to enable.')} />
          ) : (
            <>
              <div className="grid grid-cols-2 md:grid-cols-4 gap-4">
                <Card><p className="text-xs text-gray-500">{t('heartbeat.status')}</p><p className="text-lg font-bold text-gray-900 dark:text-white mt-1">{heartbeat.paused ? t('heartbeat.paused') : t('heartbeat.running')}</p></Card>
                <Card><p className="text-xs text-gray-500">{t('heartbeat.interval')}</p><p className="text-lg font-bold text-gray-900 dark:text-white mt-1">{heartbeat.interval_mins}m</p></Card>
                <Card><p className="text-xs text-gray-500">{t('heartbeat.runCount')}</p><p className="text-lg font-bold text-gray-900 dark:text-white mt-1">{heartbeat.run_count}</p></Card>
                <Card><p className="text-xs text-gray-500">{t('heartbeat.errorCount')}</p><p className="text-lg font-bold text-gray-900 dark:text-white mt-1">{heartbeat.error_count}</p></Card>
              </div>
              <Card>
                <div className="space-y-2 text-sm">
                  <p className="text-gray-500">{t('heartbeat.lastRun')}: <span className="text-gray-900 dark:text-white">{formatTime(heartbeat.last_run)}</span></p>
                  <p className="text-gray-500">{t('heartbeat.skippedBusy')}: <span className="text-gray-900 dark:text-white">{heartbeat.skipped_busy}</span></p>
                  {heartbeat.last_error && (
                    <ErrorNotice title={t('cron.lastRunFailed')} message="" error={heartbeat.last_error} announce={false} />
                  )}
                </div>
              </Card>
              <div className="flex gap-2">
                {heartbeat.paused ? (
                  <Button onClick={() => act(() => resumeHeartbeat(name!))}><PlayIcon size={16} /> {t('heartbeat.resume')}</Button>
                ) : (
                  <Button variant="secondary" onClick={() => act(() => pauseHeartbeat(name!))}><PauseIcon size={16} /> {t('heartbeat.pause')}</Button>
                )}
                <Button variant="secondary" onClick={() => act(() => triggerHeartbeat(name!))}><HeartbeatIcon size={16} /> {t('heartbeat.trigger')}</Button>
                <Button variant="secondary" onClick={() => { setIntervalError(null); setShowInterval(true); }}><ClockIcon size={16} /> {t('heartbeat.setInterval')}</Button>
              </div>
            </>
          )}
          <Modal open={showInterval} onClose={() => setShowInterval(false)} title={t('heartbeat.setInterval')}>
            <form noValidate onSubmit={(e) => { e.preventDefault(); handleSetInterval(); }} className="space-y-4">
              <Input label={`${t('heartbeat.interval')} (min)`} type="number" value={newInterval} onChange={(e) => setNewInterval(e.target.value)} />
              {intervalError !== null && <ErrorNotice title={t('errors.save')} error={intervalError} />}
              <ModalFooter>
                <Button variant="secondary" onClick={() => setShowInterval(false)}>{t('common.cancel')}</Button>
                <Button type="submit" disabled={!(parseInt(newInterval, 10) > 0)}>{t('common.save')}</Button>
              </ModalFooter>
            </form>
          </Modal>
        </div>
      )}

      {tab === 'workspaces' && project && (
        <div className="space-y-4">
          <Card>
            <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-1">{t('projects.workspaceMode', 'Multi-workspace mode')}</h3>
            <p className="text-xs text-gray-500 dark:text-gray-400 mb-4">
              {t('projects.workspaceModeHint', 'Route different chat channels to different working directories under a shared base directory.')}
            </p>
            <div className="space-y-4 max-w-lg">
              <SwitchField
                label={t('projects.workspaceModeEnable', 'Enable multi-workspace mode')}
                hint={<span className="text-warn">{t('projects.workspaceModeWarning', 'Switching modes requires a restart. The single work_dir is not used while multi-workspace mode is on.')}</span>}
                checked={workspaceMode === 'multi-workspace'}
                onChange={(on) => setWorkspaceMode(on ? 'multi-workspace' : '')}
              />
              <Input
                label={t('projects.workspaceBaseDir', 'Base directory')}
                value={workspaceBaseDir}
                onChange={(e) => { setWorkspaceBaseDir(e.target.value); setBaseDirMissing(false); }}
                aria-invalid={baseDirMissing || undefined}
                placeholder="/path/to/workspaces"
                disabled={workspaceMode !== 'multi-workspace'}
              />
              {baseDirMissing && workspaceMode === 'multi-workspace' && (
                <ErrorNotice title={t('projects.workspaceBaseDirRequired', 'Base directory is required to enable multi-workspace mode.')} message="" />
              )}
              <Button loading={savingWorkspaceMode} onClick={handleSaveWorkspaceMode}>{t('common.save')}</Button>
            </div>
          </Card>

          {workspaceMode === 'multi-workspace' && (
            <>
              <Card>
                <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-3">{t('projects.workspaceBindings', 'Channel bindings')}</h3>
                {loadingWorkspaces ? (
                  <Loading className="py-8" />
                ) : workspaceBindings.length === 0 ? (
                  <EmptyState message={t('projects.workspaceNoBindings', 'No channels are bound to a workspace yet.')} />
                ) : (
                  <div className="space-y-2">
                    {workspaceBindings.map((b) => (
                      <div
                        key={b.channel_key}
                        className="flex items-center justify-between px-4 py-3 rounded-xl border border-gray-200 dark:border-gray-700/60 bg-white dark:bg-gray-800/40"
                      >
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center gap-2">
                            <span className="text-sm font-medium text-gray-900 dark:text-white">{b.channel_name}</span>
                            <Badge variant={b.active ? 'success' : 'default'}>
                              {b.active ? t('projects.workspaceActive', 'active') : t('projects.workspaceIdle', 'idle')}
                            </Badge>
                          </div>
                          <p className="text-xs text-gray-500 dark:text-gray-400 mt-0.5 truncate">
                            <FolderIcon size={16} className="inline mr-1" />{b.workspace}
                          </p>
                        </div>
                        <Button size="sm" variant="ghost" className="text-gray-400 hover:text-red-500 shrink-0 ml-3" aria-label={`${t('providers.remove')}: ${b.channel_name || b.channel_key}`} onClick={() => handleUnbindWorkspace(b.channel_key)}>
                          <TrashIcon size={16} />
                        </Button>
                      </div>
                    ))}
                  </div>
                )}
              </Card>

              <Card>
                <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-3">{t('projects.workspaceAddBinding', 'Bind a channel')}</h3>
                <div className="space-y-3 max-w-lg">
                  <Input label={t('projects.workspaceChannelKey', 'Channel key')} value={newBindingChannelKey} onChange={(e) => setNewBindingChannelKey(e.target.value)} placeholder="slack:C0123456" />
                  <Input label={t('projects.workspaceChannelName', 'Channel name (optional)')} value={newBindingChannelName} onChange={(e) => setNewBindingChannelName(e.target.value)} placeholder="#general" />
                  <Input label={t('projects.workspacePath', 'Workspace path')} value={newBindingPath} onChange={(e) => setNewBindingPath(e.target.value)} placeholder={workspaceBaseDir ? `${workspaceBaseDir}/...` : '/path/to/workspaces/...'} />
                  {workspaceSuggestions.length > 0 && (
                    <div>
                      <p className="text-xs text-gray-400 mb-1.5">{t('projects.workspaceSuggestions', 'Unbound directories in base_dir:')}</p>
                      <div className="flex flex-wrap gap-1.5">
                        {workspaceSuggestions.map((s) => (
                          <button
                            key={s}
                            onClick={() => setNewBindingPath(s)}
                            className="text-xs px-2 py-1 rounded-md border border-gray-200 dark:border-gray-700 hover:border-accent/50 hover:bg-accent/5 transition-all text-gray-600 dark:text-gray-300"
                          >
                            {s}
                          </button>
                        ))}
                      </div>
                    </div>
                  )}
                  <Button loading={bindingWorkspace} onClick={handleBindWorkspace} disabled={!newBindingChannelKey.trim() || !newBindingPath.trim()}>
                    <PlusIcon size={16} /> {t('projects.workspaceBind', 'Bind')}
                  </Button>
                </div>
              </Card>
            </>
          )}
        </div>
      )}

      {tab === 'settings' && project && (
        <div className="space-y-4">
        {/* Agent settings */}
        <Card>
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-4">{t('projects.agentSettings', 'Agent')}</h3>
          <div className="space-y-4 max-w-lg">
            <Select
              label={t('projects.agentType', 'Agent type')}
              value={selectedAgentType}
              onChange={setSelectedAgentType}
              options={agentTypes.map(a => ({ value: a, label: a }))}
              hint={selectedAgentType !== project.agent_type && (
                <span className="text-warn">{t('projects.agentTypeChangeHint', 'Changing agent type requires restart. Incompatible providers will be removed.')}</span>
              )}
            />
            <Input label={t('projects.workDir', 'Working directory')} value={workDir} onChange={(e) => setWorkDir(e.target.value)} placeholder="/path/to/project" />
            <Select
              label={t('projects.agentMode', 'Permission mode')}
              value={agentMode}
              onChange={setAgentMode}
              options={modeOptions}
            />
          </div>
        </Card>

        {/* General settings */}
        <Card>
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-4">{t('projects.generalSettings', 'General')}</h3>
          <div className="space-y-4 max-w-lg">
            <SwitchField
              label={t('projects.replyFooter', 'Reply footer')}
              hint={t('projects.replyFooterHint', 'Master toggle for the per-turn reply footer')}
              checked={replyFooter}
              onChange={setReplyFooter}
            />
            <SwitchField
              label={t('projects.showCtxIndicator', 'Footer line 1: context')}
              hint={t('projects.showCtxIndicatorHint', 'Show model · effort · token usage · context % line in the reply footer')}
              checked={showCtxIndicator}
              onChange={setShowCtxIndicator}
            />
            <SwitchField
              label={t('projects.showWorkdirIndicator', 'Footer line 2: workdir')}
              hint={t('projects.showWorkdirIndicatorHint', 'Show workspace directory line in the reply footer')}
              checked={showWorkdirIndicator}
              onChange={setShowWorkdirIndicator}
            />
            <SwitchField
              label={t('projects.injectSender', 'Inject sender')}
              hint={t('projects.injectSenderHint', 'Prepend sender identity to messages sent to agent')}
              checked={injectSender}
              onChange={setInjectSender}
            />
            <Input label={t('projects.language')} value={language} onChange={(e) => setLanguage(e.target.value)} placeholder="en, zh, ja..." />
            <Input label={t('projects.adminFrom')} value={adminFrom} onChange={(e) => setAdminFrom(e.target.value)} placeholder="user1,user2 or *" />
            <Input label={t('projects.disabledCommands')} value={disabledCmds} onChange={(e) => setDisabledCmds(e.target.value)} placeholder="restart, upgrade, cron" />
          </div>
        </Card>

        {/* Per-platform allow_from */}
        {project.platform_configs && project.platform_configs.length > 0 && (
        <Card>
          <h3 className="text-sm font-semibold text-gray-900 dark:text-white mb-4">{t('projects.platformAccess', 'Platform access control')}</h3>
          <div className="space-y-3 max-w-lg">
            {project.platform_configs.map(pc => (
              <Input
                key={pc.type}
                label={`${pc.type} — ${t('fields.allowFrom')}`}
                value={platformAllowFrom[pc.type] ?? pc.allow_from ?? ''}
                onChange={(e) => setPlatformAllowFrom(prev => ({ ...prev, [pc.type]: e.target.value }))}
                placeholder='user1,user2 or *'
              />
            ))}
          </div>
        </Card>
        )}

        <div className="max-w-lg">
          <Button loading={saving} onClick={handleSaveSettings}>{t('common.save')}</Button>
        </div>
        <Card>
          <h3 className="text-sm font-semibold text-red-600 dark:text-red-400 mb-3">{t('projects.dangerZone', 'Danger Zone')}</h3>
          <div className="flex items-center justify-between">
            <div>
              <p className="text-sm text-gray-700 dark:text-gray-300">{t('projects.deleteTitle')}</p>
              <p className="text-xs text-gray-500 dark:text-gray-400 mt-0.5">{t('projects.deleteHint', 'Remove this project from config. Requires restart.')}</p>
            </div>
            <Button variant="danger" size="sm" onClick={() => setShowDeleteConfirm(true)}>
              <TrashIcon size={16} /> {t('common.delete')}
            </Button>
          </div>
        </Card>
        </div>
      )}

      <ConfirmDialog
        open={showDeleteConfirm}
        title={t('projects.deleteTitle')}
        confirmLabel={t('common.delete')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={handleDeleteProject}
        onClose={() => setShowDeleteConfirm(false)}
      >
        {t('projects.deleteConfirm', { name })}
      </ConfirmDialog>

      <ConfirmDialog
        open={removing !== ''}
        title={t('providers.removeTitle')}
        confirmLabel={t('providers.remove')}
        danger
        failedTitle={t('errors.delete')}
        onConfirm={async () => { await removeProvider(name!, removing); fetchAll(); }}
        onClose={() => setRemoving('')}
      >
        {t('providers.removeBody', { name: removing })}
      </ConfirmDialog>

      {/* Add Platform Modal */}
      <Modal open={showAddPlatform} onClose={() => setShowAddPlatform(false)} title={t('setup.addPlatform', 'Add platform')}>
        {!addPlatType ? (
          <div className="space-y-3">
            <p className="text-sm text-gray-500 dark:text-gray-400 mb-2">
              {t('setup.choosePlatform', 'Choose a platform to connect:')}
            </p>
            <div className="grid grid-cols-2 gap-2">
              {PLATFORM_OPTIONS.map(({ key, label, qr, abbr }) => (
                <button
                  key={key}
                  onClick={() => setAddPlatType(key)}
                  className="flex items-center gap-2.5 p-3 rounded-xl border border-gray-200 dark:border-gray-700 hover:border-accent/50 hover:bg-accent/5 transition-all text-left"
                >
                  <div className="w-9 h-9 rounded-lg bg-hover text-ink-2 flex items-center justify-center shrink-0 font-bold text-xs">
                    {abbr}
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
          </div>
        ) : isQRPlatform(addPlatType) ? (
          <PlatformSetupQR
            platformType={addPlatType as 'feishu' | 'weixin'}
            projectName={name!}
            onComplete={() => {
              setShowAddPlatform(false);
              setRestart('scanned');
            }}
            onCancel={() => setAddPlatType('')}
          />
        ) : platformMeta[addPlatType] ? (
          <PlatformManualForm
            platformType={addPlatType}
            projectName={name!}
            onComplete={() => {
              setShowAddPlatform(false);
              setRestart('platform');
            }}
            onCancel={() => setAddPlatType('')}
          />
        ) : (
          <div className="space-y-4 py-4 text-center">
            <p className="text-sm text-gray-600 dark:text-gray-400">
              {t('setup.manualHint', 'For {{platform}}, please configure credentials in config.toml and restart the service.', { platform: PLATFORM_OPTIONS.find(o => o.key === addPlatType)?.label || addPlatType })}
            </p>
            <Button variant="secondary" onClick={() => setAddPlatType('')}>{t('common.back')}</Button>
          </div>
        )}
      </Modal>

      <RestartDialog
        open={restart !== null}
        title={t(restart === 'scanned' ? 'setup.completed' : 'setup.restartRequired')}
        message={t(restart === 'deleted' ? 'setup.restartAfterDelete' : restart === 'settings' ? 'setup.restartAfterSave' : 'setup.restartHint')}
        laterLabel={t('setup.later')}
        onClose={() => {
          setRestart(null);
          if (restart === 'deleted') navigate('/projects');
          else fetchAll();
        }}
      />
    </div>
  );
}
