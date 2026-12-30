import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, List, ModalFooter, Row } from '@/components/ui';
import { isScanned, platformOptions } from '@/lib/platformOptions';
import PlatformManualForm from './PlatformManualForm';
import PlatformSetupQR from './PlatformSetupQR';

interface Props {
  project: string;
  /** For a project that doesn't exist yet. */
  workDir?: string;
  agentType?: string;
  /** Leads to the step before the list. */
  onBack?: () => void;
  onSaved: (how: 'scanned' | 'entered', restartRequired: boolean) => void;
}

/** The steps of a dialog that connect a project to a chat app: choose one, then scan a code or fill in a form. */
export default function AddPlatform({ project, workDir, agentType, onBack, onSaved }: Props) {
  const { t } = useTranslation();
  const [type, setType] = useState('');

  if (!type) {
    return (
      <>
        <p className="mb-3 text-ink-2">{t('setup.choosePlatform')}</p>
        <List>
          {platformOptions.map(({ key, label }) => (
            <Row key={key} dense title={label} meta={t(isScanned(key) ? 'setup.scanToConnect' : 'setup.manualSetup')} onClick={() => setType(key)} />
          ))}
        </List>
        {onBack && <ModalFooter><Button variant="secondary" onClick={onBack}>{t('common.back')}</Button></ModalFooter>}
      </>
    );
  }
  const target = { projectName: project, workDir, agentType, onCancel: () => setType('') };
  return isScanned(type)
    ? <PlatformSetupQR platformType={type as 'feishu' | 'weixin'} {...target} onComplete={() => onSaved('scanned', true)} />
    : <PlatformManualForm platformType={type} {...target} onComplete={(restart) => onSaved('entered', restart)} />;
}
