import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { CaretRightIcon } from '@phosphor-icons/react';
import { Button, ErrorNotice, Input, ModalFooter, SecretInput, Select, SwitchField } from '@/components/ui';
import { addPlatformToProject } from '@/api/projects';
import { validateCloudWebForm } from '@/lib/cloudWebFormValidation';
import { platformMeta, type FieldDef } from '@/lib/platformMeta';

interface Props {
  platformType: string;
  projectName: string;
  workDir?: string;
  agentType?: string;
  onComplete: (restartRequired: boolean) => void;
  onCancel: () => void;
}

export default function PlatformManualForm({ platformType, projectName, workDir, agentType, onComplete, onCancel }: Props) {
  const { t } = useTranslation();
  const meta = platformMeta[platformType];
  const [values, setValues] = useState<Record<string, any>>(() => {
    if (platformType === 'cloud_web') {
      return { transport: 'websocket' };
    }
    if (platformType === 'tuitui') {
      return { group_policy: 'allowlist', require_mention: true, history_limit: 50 };
    }
    return {};
  });
  const [saving, setSaving] = useState(false);
  const [problem, setProblem] = useState('');
  const [saveError, setSaveError] = useState<unknown>(null);

  function fieldVisible(f: FieldDef): boolean {
    if (!f.showWhen) return true;
    for (const [depKey, allowed] of Object.entries(f.showWhen)) {
      const current = String(values[depKey] ?? '');
      if (!allowed.includes(current)) return false;
    }
    return true;
  }

  function visibleFields(fields: FieldDef[]) {
    return fields.filter(fieldVisible);
  }

  const basicFields = visibleFields(meta.fields.filter(f => f.group !== 'advanced'));
  const advancedFields = visibleFields(meta.fields.filter(f => f.group === 'advanced'));

  const handleSave = async () => {
    setSaveError(null);
    setProblem('');
    const missing = meta.fields.filter(f => fieldVisible(f) && f.required && !values[f.key]);
    if (missing.length > 0) {
      setProblem(t('setup.fillIn', { fields: missing.map(f => t(f.labelKey)).join(', ') }));
      return;
    }

    if (platformType === 'cloud_web') {
      const issue = validateCloudWebForm(values);
      if (issue) {
        const field = issue.fieldLabelKey ? t(issue.fieldLabelKey) : undefined;
        setProblem(t(issue.messageKey, field ? { field } : undefined));
        return;
      }
    }

    setSaving(true);
    try {
      const opts: Record<string, any> = {};
      for (const f of meta.fields) {
        if (!fieldVisible(f)) continue;
        const v = values[f.key];
        if (v !== undefined && v !== '') {
          opts[f.key] = v;
        }
      }
      const res = await addPlatformToProject(projectName, { type: platformType, options: opts, work_dir: workDir, agent_type: agentType });
      onComplete(res.restart_required);
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const set = (key: string, val: any) => setValues(prev => ({ ...prev, [key]: val }));

  return (
    <form noValidate onSubmit={e => { e.preventDefault(); handleSave(); }} className="space-y-4">
      <p className="font-medium">{meta.label}</p>

      {basicFields.map(f => (
        <FieldInput key={f.key} field={f} value={values[f.key]} onChange={v => set(f.key, v)} t={t} />
      ))}

      {advancedFields.length > 0 && (
        <details className="group/more">
          <summary className="-ml-1 inline-flex h-11 cursor-pointer list-none items-center gap-1 rounded pr-1 text-ui text-ink-2 hover:text-ink md:h-7 [&::-webkit-details-marker]:hidden">
            <CaretRightIcon size={16} className="transition-transform duration-150 group-open/more:rotate-90" />
            {t('setup.advancedOptions')}
          </summary>
          <div className="space-y-4 pt-3">
            {advancedFields.map((f) => (
              <FieldInput key={f.key} field={f} value={values[f.key]} onChange={(v) => set(f.key, v)} t={t} />
            ))}
          </div>
        </details>
      )}

      {problem && <ErrorNotice title={problem} message="" />}
      {saveError !== null && <ErrorNotice title={t('errors.save')} error={saveError} />}

      <ModalFooter>
        <Button variant="secondary" disabled={saving} onClick={onCancel}>{t('common.back')}</Button>
        <Button type="submit" loading={saving}>{t('setup.addPlatform')}</Button>
      </ModalFooter>
    </form>
  );
}

function FieldInput({ field, value, onChange, t }: { field: FieldDef; value: any; onChange: (v: any) => void; t: (key: string) => string }) {
  const label = field.required
    ? <>{t(field.labelKey)} <span className="text-bad" aria-hidden="true">*</span></>
    : t(field.labelKey);
  const hint = field.hintKey ? t(field.hintKey) : undefined;

  if (field.type === 'select' && field.options?.length) {
    return (
      <Select
        label={label}
        hint={hint}
        value={value || field.options[0]}
        onChange={onChange}
        options={field.options.map(opt => ({ value: opt, label: opt }))}
      />
    );
  }

  if (field.type === 'boolean') {
    return <SwitchField label={t(field.labelKey)} hint={hint} checked={!!value} onChange={onChange} />;
  }

  const common = { label, hint, placeholder: field.placeholder, 'aria-required': field.required || undefined };
  if (field.type === 'password') return <SecretInput {...common} value={value || ''} onChange={(e) => onChange(e.target.value)} />;
  if (field.type === 'number') {
    return <Input {...common} type="number" value={value || ''} onChange={(e) => onChange(e.target.value ? Number(e.target.value) : '')} />;
  }
  return <Input {...common} value={value || ''} onChange={(e) => onChange(e.target.value)} autoComplete="off" />;
}
