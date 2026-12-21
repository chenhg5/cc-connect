interface Size { width: number; height: number }

export function moveHighlight(key: string, index: number, count: number): number | null;
export function findByText(labels: string[], typed: string, index: number): number;
export function placePopup(
  anchor: { top: number; bottom: number; left: number },
  popup: Size,
  viewport: Size,
  gap?: number,
  margin?: number,
): { top: number; left: number; maxHeight: number };
