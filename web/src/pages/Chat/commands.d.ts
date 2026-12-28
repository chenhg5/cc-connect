export type CommandGroup = 'session' | 'settings' | 'info' | 'advanced';
export interface Command { cmd: string; labelKey: string; group: CommandGroup }

export const commands: Command[];
export function commandQuery(text: string): string | null;
export function findCommands(query: string, label: (key: string) => string): Command[];
export function opensPanel(text: string): string | null;
