import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Fields, Input, LoadError, Loading, SaveBar, Section, Select, StaleNotice, SwitchField } from '@/components/ui';
import { useDraft } from '@/hooks/useDraft';
import { useLoad } from '@/hooks/useLoad';
import { getGlobalSettings, updateGlobalSettings, type GlobalSettings as Settings } from '@/api/settings';
import { SERVER_LANGUAGES } from '@/lib/languages';
import { attempt, toast } from '@/store/toast';

const LOG_LEVELS = ['debug', 'info', 'warn', 'error'];

/** What the server uses for a value that isn't in the config. */
async function loadSettings(signal: AbortSignal): Promise<Settings> {
  const s = await getGlobalSettings(signal);
  return {
    language: s.language || 'en',
    attachment_send: s.attachment_send || '',
    log_level: s.log_level || 'info',
    idle_timeout_mins: s.idle_timeout_mins ?? 120,
    thinking_messages: s.thinking_messages ?? true,
    commentary_messages: s.commentary_messages ?? false,
    thinking_max_len: s.thinking_max_len ?? 300,
    tool_messages: s.tool_messages ?? true,
    tool_max_len: s.tool_max_len ?? 500,
    stream_preview_enabled: s.stream_preview_enabled ?? true,
    stream_preview_interval_ms: s.stream_preview_interval_ms ?? 1500,
    rate_limit_max_messages: s.rate_limit_max_messages ?? 20,
    rate_limit_window_secs: s.rate_limit_window_secs ?? 60,
  };
}

/** The settings that every project shares. */
export default function GlobalSettings() {
  const { t } = useTranslation();
  const { data, error, stale, reload } = useLoad(loadSettings);
  // Without the current values the form would show defaults, and Save would write them.
  if (!data) return error === undefined ? <Loading /> : <LoadError error={error} onRetry={reload} hint={t('settings.loadFailedHint')} />;
  return (
    <>
      {stale && <StaleNotice onRetry={reload} />}
      <Form saved={data} reload={reload} />
    </>
  );
}

type Numbers = 'idle_timeout_mins' | 'thinking_max_len' | 'tool_max_len' | 'stream_preview_interval_ms' | 'rate_limit_max_messages' | 'rate_limit_window_secs';
type Switches = 'thinking_messages' | 'commentary_messages' | 'tool_messages' | 'stream_preview_enabled';

function Form({ saved, reload }: { saved: Settings; reload: () => Promise<boolean> }) {
  const { t } = useTranslation();
  const { values, set, changed, discard, settle } = useDraft(saved);
  const [saving, setSaving] = useState(false);

  const save = async () => {
    setSaving(true);
    if (await attempt(() => updateGlobalSettings(values), t('errors.save'))) {
      // Without the new values the form would fall back to the old ones, and the next save would write them.
      if (await reload()) settle(values);
      toast(t('common.saved'));
    }
    setSaving(false);
  };

  const number = (key: Numbers, name: string, min = 0) => (
    <Input
      type="number"
      min={min}
      label={t(`settings.${name}`)}
      hint={t(`settings.${name}Hint`)}
      value={values[key]}
      onChange={(e) => set({ [key]: parseInt(e.target.value, 10) || 0 })}
    />
  );
  const toggle = (key: Switches, name: string) => (
    <SwitchField label={t(`settings.${name}`)} hint={t(`settings.${name}Hint`)} checked={values[key]} onChange={(on) => set({ [key]: on })} />
  );

  return (
    <>
      <Section title={t('settings.agents')}>
        <Fields>
          <Select label={t('settings.language')} hint={t('settings.languageHint')} value={values.language} onChange={(language) => set({ language })} options={SERVER_LANGUAGES} />
          <Select
            label={t('settings.attachmentSend')}
            hint={t('settings.attachmentSendHint')}
            value={values.attachment_send}
            onChange={(attachment_send) => set({ attachment_send })}
            options={[{ value: '', label: t('settings.default') }, { value: 'on', label: t('settings.on') }, { value: 'off', label: t('settings.off') }]}
          />
          {number('idle_timeout_mins', 'idleTimeout')}
        </Fields>
      </Section>
      <Section title={t('settings.display')}>
        <Fields>
          {toggle('thinking_messages', 'thinkingMessages')}
          {toggle('commentary_messages', 'commentaryMessages')}
          {number('thinking_max_len', 'thinkingMaxLen')}
          {toggle('tool_messages', 'toolMessages')}
          {number('tool_max_len', 'toolMaxLen')}
          {toggle('stream_preview_enabled', 'streamPreviewEnabled')}
          {number('stream_preview_interval_ms', 'streamPreviewInterval', 100)}
        </Fields>
      </Section>
      <Section title={t('settings.rateLimit')}>
        <Fields>
          {number('rate_limit_max_messages', 'rlMaxMessages')}
          {number('rate_limit_window_secs', 'rlWindowSecs', 1)}
        </Fields>
      </Section>
      <Section title={t('settings.log')}>
        <Fields>
          <Select label={t('settings.logLevel')} value={values.log_level} onChange={(log_level) => set({ log_level })} options={LOG_LEVELS.map((level) => ({ value: level, label: level }))} />
        </Fields>
      </Section>
      <SaveBar changed={changed} saving={saving} onSave={save} onDiscard={discard} />
    </>
  );
}
