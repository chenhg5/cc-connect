import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { getSession, listSessions, type SessionDetail } from '@/api/sessions';
import { fetchBridgeConfig, useBridgeSocket, type BridgeIncoming } from '@/hooks/useBridgeSocket';
import { useLoad } from '@/hooks/useLoad';
import { frameBelongsToView } from './bridgeFrameFilter';
import { opensPanel } from './commands';
import { applyFrame, fromHistory, ownMessage, type ChatMessage } from './messages';

const HISTORY_LIMIT = 200;

/** A command whose answer opens in a dialog. */
export interface CommandRun {
  command: string;
  answer?: ChatMessage;
}

const isAnswer = (frame: BridgeIncoming) => ['reply', 'card', 'buttons'].includes(frame.type);

/**
 * One conversation of a project: its saved messages, and what is said while it is open. Without a session it is the
 * chat of this web UI, which has a key of its own in each project.
 */
export function useConversation(project: string, sessionId?: string) {
  const webKey = `bridge:web-admin:${project}`;

  const load = useCallback(async (signal: AbortSignal): Promise<{ session: SessionDetail | null }> => {
    let id = sessionId;
    if (!id) {
      const { sessions } = await listSessions(project, signal);
      id = sessions?.find((s) => s.session_key === webKey && s.active)?.id;
    }
    return { session: id ? await getSession(project, id, HISTORY_LIMIT, signal) : null };
  }, [project, sessionId, webKey]);
  const { data, error, stale, reload } = useLoad(load);
  const session = data?.session ?? null;

  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [typing, setTyping] = useState(false);
  useLayoutEffect(() => { if (data) setMessages(fromHistory(data.session?.history)); }, [data]);

  // The dialog of a command. `waiting` is set until its answer is here.
  const [run, setRun] = useState<CommandRun | null>(null);
  const waiting = useRef(false);

  // The address can lead to another chat while the page stays. What was asked in the old one isn't meant for the new one.
  useLayoutEffect(() => {
    waiting.current = false;
    setRun(null);
    setTyping(false);
  }, [sessionId]);

  const { data: bridge } = useLoad(fetchBridgeConfig);
  const { port, path } = bridge?.config ?? {};
  // The same object after a refresh, so that the connection stays.
  const bridgeCfg = useMemo(() => (path === undefined ? null : { port: port ?? 0, path }), [port, path]);

  // Messages run in the chat on screen, even when its user has gone on to another one: the engine leaves that alone.
  const sessionKey = (sessionId && session?.session_key) || webKey;
  const view = useRef({ sessionKey, pickedSessionId: '', pickedIsActive: false });
  view.current = {
    sessionKey: sessionId && !session ? '' : sessionKey,
    pickedSessionId: sessionId ?? '',
    pickedIsActive: !!session?.active,
  };

  const previews = useRef(0);
  const ack = useRef<(refId: string, handle: string) => void>(() => {});
  const onMessage = useCallback((frame: BridgeIncoming) => {
    const handle = `web-preview-${++previews.current}`;
    // The engine waits for this before it goes on writing, also for a chat of the same user that isn't on screen.
    if (frame.type === 'preview_start' && (!view.current.sessionKey || frame.session_key === view.current.sessionKey)) {
      ack.current(frame.ref_id, handle);
    }
    if (!frameBelongsToView(frame as { session_key?: string; session_id?: string }, view.current)) return;
    if (frame.type === 'typing_start') setTyping(true);
    else if (frame.type === 'typing_stop' || isAnswer(frame) || (frame.type === 'reply_stream' && frame.done)) setTyping(false);
    if (waiting.current && isAnswer(frame)) {
      waiting.current = false;
      const [answer] = applyFrame([], frame);
      setRun((current) => current && { ...current, answer });
      return;
    }
    setMessages((current) => applyFrame(current, frame, handle));
  }, []);

  const socket = useBridgeSocket({ bridgeCfg, sessionKey, sessionId, projectName: project, onMessage });
  ack.current = socket.sendPreviewAck;
  const connected = socket.status === 'connected';

  // Answers that came while the connection was down are only in the history. A question that waits for a click isn't.
  const wasConnected = useRef(false);
  const last = useRef<ChatMessage | undefined>(undefined);
  last.current = messages[messages.length - 1];
  useEffect(() => {
    if (!connected) {
      setTyping(false);
      return;
    }
    if (wasConnected.current && !last.current?.card && !last.current?.buttons) reload();
    wasConnected.current = true;
  }, [connected]); // eslint-disable-line react-hooks/exhaustive-deps

  const send = (text: string) => {
    const command = opensPanel(text);
    if (command) {
      waiting.current = true;
      setRun({ command });
    } else {
      setMessages((current) => [...current, ownMessage(text)]);
    }
    socket.sendMessage(text);
  };

  /** Presses a button of a card. In the dialog of a command, the answer takes the place of the card. */
  const act = (value: string) => {
    if (!connected) return;
    waiting.current = !!run;
    socket.sendCardAction(value);
  };

  return {
    session, loaded: data !== undefined, error, stale, reload,
    messages, typing, bridge, status: socket.status, connected, send, act,
    run,
    closeRun: () => {
      waiting.current = false;
      setRun(null);
    },
    /** Empties the screen for a new chat. */
    clear: () => setMessages([]),
  };
}
