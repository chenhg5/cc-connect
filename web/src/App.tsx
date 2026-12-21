import { Routes, Route, Navigate, useLocation, useParams, useSearchParams } from 'react-router-dom';
import { useAuthStore } from '@/store/auth';
import { IconContext } from '@phosphor-icons/react';
import { Toaster } from '@/components/ui';
import { chatPath } from '@/lib/paths';
import Layout from '@/components/Layout/Layout';
import Login from '@/pages/Login';
import Dashboard from '@/pages/Dashboard';
import ProjectList from '@/pages/Projects/ProjectList';
import ProjectDetail from '@/pages/Projects/ProjectDetail';
import ChatList from '@/pages/Chat/ChatList';
import ChatView from '@/pages/Chat/ChatView';
import CronList from '@/pages/Cron/CronList';
import SystemConfig from '@/pages/System/Config';
import ProviderList from '@/pages/Providers/ProviderList';
import SkillList from '@/pages/Skills/SkillList';
import SettingsLayout from '@/pages/Settings/SettingsLayout';
import NotFound from '@/pages/NotFound';

// Icons only decorate: the control or text beside them carries the name.
const icons = { color: 'currentColor', size: 16, weight: 'regular', 'aria-hidden': true } as const;

function ProtectedRoute({ children }: { children: React.ReactNode }) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  if (!isAuthenticated) return <Navigate to="/login" replace />;
  return <>{children}</>;
}

// The key gives each project a page of its own, so that nothing of one is left over in another.
const ProjectPage = () => <ProjectDetail key={useParams().name} />;
const ChatPage = () => <ChatView key={useParams().name} />;

/** Leads to a new address and keeps what follows the path. */
function Moved({ to }: { to: string }) {
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: to, search, hash }} replace />;
}

/** The chat used to be the `session` parameter. */
function OldChatAddress() {
  const { name = '' } = useParams();
  const [params] = useSearchParams();
  const { hash } = useLocation();
  const session = params.get('session') || undefined;
  const others = new URLSearchParams(params);
  others.delete('session');
  return <Navigate to={{ pathname: chatPath(name, session), search: others.toString(), hash }} replace />;
}

/** Where the pages were before; bookmarks and shared links still work. */
const oldAddresses = {
  chat: '/chats',
  cron: '/schedule',
  providers: '/settings/providers',
  skills: '/settings/skills',
  system: '/settings',
};

export default function App() {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);

  return (
    <IconContext.Provider value={icons}>
      <Routes>
        <Route path="/login" element={isAuthenticated ? <Navigate to="/" replace /> : <Login />} />
        <Route element={<ProtectedRoute><Layout /></ProtectedRoute>}>
          <Route index element={<Dashboard />} />
          <Route path="chats" element={<ChatList />} />
          <Route path="chats/:name/:session?" element={<ChatPage />} />
          <Route path="schedule" element={<CronList />} />
          <Route path="projects" element={<ProjectList />} />
          <Route path="projects/:name" element={<ProjectPage />} />
          <Route path="settings" element={<SettingsLayout />}>
            <Route index element={<SystemConfig />} />
            <Route path="providers" element={<ProviderList />} />
            <Route path="skills" element={<SkillList />} />
          </Route>
          {Object.entries(oldAddresses).map(([from, to]) => (
            <Route key={from} path={from} element={<Moved to={to} />} />
          ))}
          <Route path="chat/:name" element={<OldChatAddress />} />
          <Route path="*" element={<NotFound />} />
        </Route>
      </Routes>
      <Toaster />
    </IconContext.Provider>
  );
}
