import { ChatCircleIcon, ClockIcon, FolderIcon, GearSixIcon, HouseIcon } from '@phosphor-icons/react';

/** The five places of the app. */
export const places = {
  home: { path: '/', icon: HouseIcon },
  chats: { path: '/chats', icon: ChatCircleIcon },
  schedule: { path: '/schedule', icon: ClockIcon },
  projects: { path: '/projects', icon: FolderIcon },
  settings: { path: '/settings', icon: GearSixIcon },
} as const;

export type Place = keyof typeof places;
