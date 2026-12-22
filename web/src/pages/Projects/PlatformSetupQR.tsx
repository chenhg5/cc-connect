import { useState, useEffect, useRef, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { QRCodeSVG } from 'qrcode.react';
import { Button, ErrorNotice, ModalFooter, Spinner } from '@/components/ui';
import {
  setupFeishuBegin, setupFeishuPoll, setupFeishuSave,
  setupWeixinBegin, setupWeixinPoll, setupWeixinSave,
} from '@/api/setup';

type PlatformKind = 'feishu' | 'lark' | 'weixin';
type Phase = 'idle' | 'loading' | 'scanning' | 'scanned' | 'expired' | 'denied' | 'error' | 'saving';

interface Props {
  platformType: PlatformKind;
  projectName: string;
  workDir?: string;
  agentType?: string;
  /** The platform has been saved. It works after a restart. */
  onComplete: () => void;
  onCancel: () => void;
}

export default function PlatformSetupQR({ platformType, projectName, workDir, agentType, onComplete, onCancel }: Props) {
  const { t } = useTranslation();
  const [phase, setPhase] = useState<Phase>('idle');
  const [qrUrl, setQrUrl] = useState('');
  const [error, setError] = useState<unknown>(null);
  const cancelledRef = useRef(false);
  const pollingRef = useRef(false);

  // Feishu state
  const feishuRef = useRef({ deviceCode: '', baseUrl: '', interval: 5 });
  // Weixin state
  const weixinRef = useRef({ qrKey: '' });

  useEffect(() => {
    return () => { cancelledRef.current = true; };
  }, []);

  const isFeishu = platformType === 'feishu' || platformType === 'lark';

  const startFeishuFlow = useCallback(async () => {
    setPhase('loading');
    setError(null);
    cancelledRef.current = false;
    pollingRef.current = false;
    try {
      const res = await setupFeishuBegin();
      feishuRef.current = {
        deviceCode: res.device_code,
        baseUrl: '',
        interval: res.interval || 5,
      };
      setQrUrl(res.qr_url);
      setPhase('scanning');
      pollFeishu();
    } catch (e) {
      setError(e);
      setPhase('error');
    }
  }, []);

  const pollFeishu = useCallback(async () => {
    if (pollingRef.current) return;
    pollingRef.current = true;

    const poll = async () => {
      while (!cancelledRef.current) {
        try {
          const res = await setupFeishuPoll(feishuRef.current.deviceCode, feishuRef.current.baseUrl || undefined);
          if (cancelledRef.current) break;
          if (res.base_url) feishuRef.current.baseUrl = res.base_url;
          if (res.slow_down) feishuRef.current.interval += 5;

          switch (res.status) {
            case 'completed':
              setPhase('saving');
              await setupFeishuSave({
                project: projectName,
                app_id: res.app_id!,
                app_secret: res.app_secret!,
                platform_type: res.platform || 'feishu',
                owner_open_id: res.owner_open_id,
                work_dir: workDir,
                agent_type: agentType,
              });
              pollingRef.current = false;
              onComplete();
              return;
            case 'denied':
              setPhase('denied');
              pollingRef.current = false;
              return;
            case 'expired':
              setPhase('expired');
              pollingRef.current = false;
              return;
            case 'error':
              setError(res.error || '');
              setPhase('error');
              pollingRef.current = false;
              return;
          }
        } catch (e) {
          if (cancelledRef.current) break;
          setError(e);
          setPhase('error');
          pollingRef.current = false;
          return;
        }
        await sleep(feishuRef.current.interval * 1000);
      }
      pollingRef.current = false;
    };
    poll();
  }, [projectName]);

  const startWeixinFlow = useCallback(async () => {
    setPhase('loading');
    setError(null);
    cancelledRef.current = false;
    pollingRef.current = false;
    try {
      const res = await setupWeixinBegin();
      const qrKey = res.qr_key;
      weixinRef.current.qrKey = qrKey;
      setQrUrl(res.qr_url);
      setPhase('scanning');

      let consecutiveErrors = 0;
      while (!cancelledRef.current) {
        try {
          const pollRes = await setupWeixinPoll(qrKey);
          consecutiveErrors = 0;
          if (cancelledRef.current) break;

          switch (pollRes.status) {
            case 'scaned':
              setPhase('scanned');
              break;
            case 'confirmed':
              setPhase('saving');
              await setupWeixinSave({
                project: projectName,
                token: pollRes.bot_token!,
                base_url: pollRes.base_url,
                ilink_bot_id: pollRes.ilink_bot_id,
                ilink_user_id: pollRes.ilink_user_id,
                work_dir: workDir,
                agent_type: agentType,
              });
              onComplete();
              return;
            case 'expired':
              setPhase('expired');
              return;
          }
        } catch (e) {
          if (cancelledRef.current) break;
          consecutiveErrors++;
          if (consecutiveErrors >= 5) {
            setError(e);
            setPhase('error');
            return;
          }
        }
        await sleep(500);
      }
    } catch (e) {
      setError(e);
      setPhase('error');
    }
  }, [projectName]);

  const startFlow = isFeishu ? startFeishuFlow : startWeixinFlow;

  const handleRetry = () => {
    cancelledRef.current = false;
    pollingRef.current = false;
    startFlow();
  };

  const waiting = { scanning: 'setup.waitingScan', scanned: 'setup.waitingConfirm', saving: 'setup.savingConfig' }[phase as string];
  const ended = phase === 'expired' || phase === 'denied' || phase === 'error';

  return (
    <div>
      <div role="status" className="flex min-h-[320px] flex-col items-center justify-center gap-4 text-center">
        {phase === 'idle' && (
          <p className="max-w-xs text-ink-2">
            {t('setup.qrDescription', { platform: t(isFeishu ? 'setup.feishuLabel' : 'setup.weixinLabel') })}
          </p>
        )}
        {(phase === 'loading' || waiting) && (
          <>
            {/* The code needs a white ground in both themes. Its place is kept while it is made. */}
            <div className="h-[234px] w-[234px] rounded-lg border border-line bg-white p-4">
              {waiting && <QRCodeSVG value={qrUrl} size={200} level="M" />}
            </div>
            <p className="max-w-xs text-ink">
              {t(phase === 'loading' ? 'setup.generating' : phase === 'scanned' ? 'setup.scannedConfirm' : isFeishu ? 'setup.scanFeishu' : 'setup.scanWeixin')}
            </p>
            {waiting && <p className="flex items-center gap-2 text-ui text-ink-2"><Spinner /> {t(waiting)}</p>}
          </>
        )}
        {(phase === 'expired' || phase === 'denied') && <p>{t(`setup.${phase}`)}</p>}
        {phase === 'error' && <ErrorNotice title={t('errors.action')} error={error} className="max-w-sm text-left" />}
      </div>
      <ModalFooter>
        <Button variant="secondary" onClick={onCancel}>{t('common.back')}</Button>
        {phase === 'idle' && <Button onClick={startFlow}>{t('setup.startQR')}</Button>}
        {ended && <Button onClick={handleRetry}>{t('setup.retry')}</Button>}
      </ModalFooter>
    </div>
  );
}

function sleep(ms: number): Promise<void> {
  return new Promise(resolve => setTimeout(resolve, ms));
}
