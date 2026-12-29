import { useId, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { XIcon } from '@phosphor-icons/react';
import { Button, ErrorNotice, IconButton, Input, Modal, ModalFooter, SecretInput, Select, ToggleGroup, boxClass } from '@/components/ui';
import { labelClass } from '@/components/ui/Fields';
import type { GlobalProvider, ProviderModel } from '@/api/providers';
import { agentName } from '@/lib/names';
import { cn } from '@/lib/utils';
import { buildPerAgentConfigs, mergePerAgentToForm, type AgentConfigEntry } from './providerConfig';

const AGENTS = ['claudecode', 'codex', 'droid', 'gemini', 'opencode', 'cursor', 'kimi', 'qoder', 'acp'];

interface Props {
  /** The provider to change, or what a new one starts with. */
  provider: GlobalProvider;
  isNew: boolean;
  onClose: () => void;
  onSave: (provider: GlobalProvider) => Promise<void>;
}

export default function ProviderForm({ provider, isNew, onClose, onSave }: Props) {
  const { t } = useTranslation();
  const [form, setForm] = useState(provider);
  const [keyChanged, setKeyChanged] = useState(false);
  const [perAgent, setPerAgent] = useState(() => buildPerAgentConfigs(provider));
  const [shownAgent, setShownAgent] = useState('');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const agents = form.agent_types || [];
  // Two agents or more can each have an address and models of their own.
  const several = agents.length >= 2;
  const agent = agents.includes(shownAgent) ? shownAgent : agents[0];
  const keySaved = !isNew && !!provider.api_key_set;

  const change = (fields: Partial<GlobalProvider>) => setForm((old) => ({ ...old, ...fields }));

  const chooseAgents = (next: string[]) => {
    change({ agent_types: next });
    setPerAgent((old) => Object.fromEntries(next.map((name) => [name, old[name] ?? {
      base_url: form.base_url || '',
      model: form.model || '',
      models: [...(form.models || [])],
      wire_api: name === 'codex' ? form.codex?.wire_api || '' : undefined,
    }])));
  };

  const save = async () => {
    if (!form.name.trim()) return;
    setSaving(true);
    setError(null);
    try {
      const final = { ...(several ? mergePerAgentToForm(form, perAgent) : form) };
      if (!isNew && !keyChanged) delete final.api_key;
      await onSave(final);
    } catch (e) {
      setError(e);
      setSaving(false);
    }
  };

  return (
    <Modal open onClose={onClose} busy={saving} title={t(isNew ? 'globalProviders.add' : 'globalProviders.edit')}>
      <form noValidate onSubmit={(e) => { e.preventDefault(); save(); }} className="space-y-5">
        <Input label={t('globalProviders.form.name')} value={form.name} onChange={(e) => change({ name: e.target.value })} placeholder="my-provider" disabled={!isNew} autoComplete="off" />
        <SecretInput
          label={t('providers.apiKey')}
          value={form.api_key || ''}
          onChange={(e) => { change({ api_key: e.target.value }); setKeyChanged(true); }}
          placeholder={keySaved && !keyChanged ? t('globalProviders.form.keySaved') : undefined}
          hint={keySaved && (keyChanged && !form.api_key ? t('globalProviders.form.keyCleared') : (
            <button type="button" onClick={() => { change({ api_key: '' }); setKeyChanged(true); }} className="rounded underline underline-offset-2 hover:text-ink">
              {t('globalProviders.form.clearKey')}
            </button>
          ))}
        />
        <ToggleGroup
          label={t('globalProviders.form.agentTypes')}
          hint={t('globalProviders.form.agentTypesHint')}
          options={AGENTS.map((value) => ({ value, label: agentName(value) }))}
          values={agents}
          onChange={chooseAgents}
        />

        {several ? (
          <>
            <Select
              label={t('globalProviders.form.settingsFor')}
              hint={t('globalProviders.form.perAgentHint')}
              value={agent}
              onChange={setShownAgent}
              options={agents.map((value) => ({ value, label: agentName(value) }))}
            />
            <Endpoint key={agent} agent={agent} config={perAgent[agent]} onChange={(config) => setPerAgent((old) => ({ ...old, [agent]: config }))} />
          </>
        ) : (
          <Endpoint
            config={{ base_url: form.base_url || '', model: form.model || '', models: form.models || [] }}
            onChange={({ base_url, model, models }) => change({ base_url, model, models })}
          />
        )}

        <Select
          label={t('globalProviders.form.thinking')}
          value={form.thinking || ''}
          onChange={(thinking) => change({ thinking })}
          options={[
            { value: '', label: t('globalProviders.form.thinkingDefault') },
            { value: 'enabled', label: t('settings.on') },
            { value: 'disabled', label: t('settings.off') },
          ]}
        />

        {error !== null && <ErrorNotice title={t('errors.save')} error={error} />}
        <ModalFooter>
          <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
          <Button type="submit" disabled={!form.name.trim()} loading={saving}>{t('common.save')}</Button>
        </ModalFooter>
      </form>
    </Modal>
  );
}

/** Where the models are and which ones there are. */
function Endpoint({ agent, config, onChange }: { agent?: string; config: AgentConfigEntry; onChange: (config: AgentConfigEntry) => void }) {
  const { t } = useTranslation();
  return (
    <>
      <Input label={t('globalProviders.form.baseUrl')} value={config.base_url} onChange={(e) => onChange({ ...config, base_url: e.target.value })} placeholder="https://api.example.com/v1" autoComplete="off" />
      <Input
        label={t('globalProviders.form.model')}
        hint={t('globalProviders.form.modelHint')}
        value={config.model}
        onChange={(e) => onChange({ ...config, model: e.target.value })}
        placeholder="model-name"
        autoComplete="off"
      />
      <Models
        models={config.models}
        chosen={config.model}
        onChange={(models) => onChange({ ...config, models })}
        onChoose={(model) => onChange({ ...config, model })}
      />
      {agent === 'codex' && (
        <Select
          label={t('globalProviders.form.codexWireApi')}
          value={config.wire_api || ''}
          onChange={(value) => onChange({ ...config, wire_api: value || undefined })}
          options={[{ value: '', label: t('settings.default') }, { value: 'responses', label: 'responses' }, { value: 'chat', label: 'chat' }]}
        />
      )}
    </>
  );
}

interface ModelsProps {
  models: ProviderModel[];
  /** The default model. */
  chosen: string;
  onChange: (models: ProviderModel[]) => void;
  onChoose: (model: string) => void;
}

function Models({ models, chosen, onChange, onChoose }: ModelsProps) {
  const { t } = useTranslation();
  const id = useId();
  const [name, setName] = useState('');

  const add = () => {
    const model = name.trim();
    if (!model || models.some((m) => m.model === model)) return;
    onChange([...models, { model }]);
    setName('');
  };

  return (
    <div role="group" aria-labelledby={id} className="space-y-1.5">
      <p id={id} className={labelClass}>{t('globalProviders.form.models')}</p>
      {models.length > 0 && (
        <ul className={cn(boxClass, 'divide-y divide-line')}>
          {models.map(({ model }) => (
            <li key={model} className="flex min-h-11 items-center gap-2 pl-3 md:min-h-9 md:pr-1">
              <span className="min-w-0 flex-1 truncate text-ui">{model}</span>
              {model === chosen
                ? <span className="px-2.5 text-ui text-ink-3">{t('globalProviders.form.defaultConfig')}</span>
                : (
                  <Button variant="secondary" size="sm" onClick={() => onChoose(model)} aria-label={`${t('globalProviders.form.setDefault')}: ${model}`}>
                    {t('globalProviders.form.setDefault')}
                  </Button>
                )}
              <IconButton size="sm" label={`${t('providers.remove')}: ${model}`} onClick={() => onChange(models.filter((m) => m.model !== model))}>
                <XIcon size={16} />
              </IconButton>
            </li>
          ))}
        </ul>
      )}
      <div className="flex gap-2">
        <div className="flex-1">
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => { if (e.key === 'Enter' && !e.nativeEvent.isComposing) { e.preventDefault(); add(); } }}
            placeholder="model-name"
            aria-label={t('globalProviders.form.addModel')}
            autoComplete="off"
          />
        </div>
        <Button variant="secondary" onClick={add} disabled={!name.trim()}>{t('globalProviders.addPreset')}</Button>
      </div>
      <p className="text-sm text-ink-2 md:text-ui">{t('globalProviders.form.modelsHint')}</p>
    </div>
  );
}
