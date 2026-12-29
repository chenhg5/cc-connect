export function frameBelongsToView(
  frame: { session_key?: string; session_id?: string },
  view: { sessionKey: string; pickedSessionId: string; pickedIsActive: boolean },
): boolean;
