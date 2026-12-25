import type { BridgeIncoming } from '@/hooks/useBridgeSocket';

export interface ButtonData { text: string; data: string }

export interface ChatMessage {
  id: string;
  role: 'user' | 'assistant';
  content: string;
  card?: any;
  buttons?: ButtonData[][];
  /** Still being written. */
  streaming?: boolean;
  /** Names a message that the server changes or removes later. */
  handle?: string;
  timestamp?: string;
}

export function fromHistory(history?: { role: string; content: string; timestamp?: string }[] | null): ChatMessage[];
export function ownMessage(content: string, now?: Date): ChatMessage;
export function applyFrame(messages: ChatMessage[], frame: BridgeIncoming, handle?: string, now?: Date): ChatMessage[];
export function startsNewTime(previous: ChatMessage | undefined, message: ChatMessage): boolean;
