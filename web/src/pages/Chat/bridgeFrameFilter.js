/**
 * Reports whether a bridge frame belongs to the session shown in the chat.
 *
 * Frames for a message sent with a picked session carry that session's
 * `session_id`; they belong only to that session. Untagged frames come from
 * the chat's active session, so they show when no session is picked or the
 * picked session is the active one.
 *
 * @param {{session_key?: string, session_id?: string}} frame
 * @param {{sessionKey: string, pickedSessionId: string, pickedIsActive: boolean}} view
 */
export function frameBelongsToView(frame, view) {
  if (frame.session_key && view.sessionKey && frame.session_key !== view.sessionKey) {
    return false;
  }
  if (frame.session_id) {
    return frame.session_id === view.pickedSessionId;
  }
  return !view.pickedSessionId || view.pickedIsActive;
}
