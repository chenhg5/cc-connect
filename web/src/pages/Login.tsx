import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import Logo from '@/components/Layout/Logo';
import { Button, SecretInput, Select } from '@/components/ui';
import { useAuthStore } from '@/store/auth';
import { api } from '@/api/client';
import { getStatus } from '@/api/status';
import { loginErrorKey } from '@/lib/errorMessage';
import { useAppearance } from '@/pages/Settings/Appearance';

export default function Login() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const save = useAuthStore((s) => s.login);
  const { theme, language } = useAppearance();
  const [token, setToken] = useState('');
  // The key of the message, so that it follows the language.
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(false);
  const linkTried = useRef(false);

  useEffect(() => { document.title = 'CC-Connect'; }, []);

  const connect = useCallback(async (entered: string) => {
    setLoading(true);
    setError('');
    try {
      api.setToken(entered);
      await getStatus();
      save(entered);
      navigate('/', { replace: true });
    } catch (e) {
      setError(loginErrorKey(e));
      api.setToken('');
    } finally {
      setLoading(false);
    }
  }, [save, navigate]);

  // A link can carry the token.
  useEffect(() => {
    const given = searchParams.get('token');
    if (!given || linkTried.current) return;
    linkTried.current = true;
    setToken(given);
    connect(given);
  }, [searchParams, connect]);

  return (
    <main className="flex min-h-dvh flex-col bg-side px-4 text-sm text-ink">
      <div className="flex justify-end gap-2 py-4">
        <div className="w-36"><Select aria-label={t('settings.interfaceLanguage')} {...language} /></div>
        <div className="w-44"><Select aria-label={t('settings.theme')} {...theme} /></div>
      </div>
      <div className="flex flex-1 items-center justify-center pb-[16vh] pt-8">
        <form
          noValidate
          onSubmit={(e) => { e.preventDefault(); if (token.trim()) connect(token.trim()); }}
          className="enter w-full max-w-[380px] space-y-5 rounded-xl border border-line bg-card p-6 md:p-8"
        >
          <div>
            <Logo className="mb-5 h-9 w-9" />
            <h1 className="text-xl font-semibold">{t('login.title')}</h1>
            <p className="mt-1 text-ui text-ink-2">{t('login.subtitle')}</p>
          </div>
          <SecretInput
            label={t('login.token')}
            hint={t('login.tokenHint')}
            error={error && <span role="alert">{t(error)}</span>}
            value={token}
            onChange={(e) => { setToken(e.target.value); setError(''); }}
            autoFocus
          />
          <Button type="submit" className="w-full" disabled={!token.trim()} loading={loading}>{t('login.connect')}</Button>
        </form>
      </div>
    </main>
  );
}
