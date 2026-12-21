import { create } from 'zustand';

export interface ToastItem {
  id: number;
  text: string;
  /** What went wrong. A toast with an error stays until it is closed. */
  error?: unknown;
}

const SHOW_MS = 5000;
let nextId = 1;

interface ToastState {
  items: ToastItem[];
  show: (text: string, error?: unknown) => void;
  dismiss: (id: number) => void;
}

export const useToastStore = create<ToastState>((set, get) => ({
  items: [],
  show: (text, error) => {
    const id = nextId++;
    // The same message again replaces the first one, so repeated clicks don't pile up.
    set({ items: [...get().items.filter((item) => item.text !== text), { id, text, error }].slice(-3) });
    if (error === undefined) setTimeout(() => get().dismiss(id), SHOW_MS);
  },
  dismiss: (id) => set({ items: get().items.filter((item) => item.id !== id) }),
}));

export const toast = (text: string) => useToastStore.getState().show(text);

export function toastError(text: string, error: unknown) {
  // An expired sign-in already leads to the login page.
  if ((error as { status?: number } | null)?.status === 401) return;
  useToastStore.getState().show(text, error ?? new Error());
}

/** Runs an action and reports whether it worked. A failure is shown with `failed` as its title. */
export async function attempt(action: () => Promise<unknown>, failed: string): Promise<boolean> {
  try {
    await action();
    return true;
  } catch (error) {
    toastError(failed, error);
    return false;
  }
}
