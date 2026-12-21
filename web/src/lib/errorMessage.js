const byStatus = { 403: 'errors.forbidden', 404: 'errors.notFound', 429: 'errors.tooMany' };

/**
 * Translation key that explains a failed request. The API client sets `status`
 * only when cc-connect itself answered; anything else means it wasn't reached.
 * A plain text is a problem that cc-connect reported in a successful answer.
 */
export function errorMessageKey(error) {
  if (typeof error?.status === 'number') return byStatus[error.status] ?? 'errors.server';
  return typeof error === 'string' ? 'errors.server' : 'errors.unreachable';
}

const refusedInput = [400, 409, 422];

/** Like errorMessageKey, for a request that changes something and may have been refused for what was entered. */
export function actionErrorKey(error) {
  return refusedInput.includes(error?.status) ? 'errors.rejected' : errorMessageKey(error);
}

export function loginErrorKey(error) {
  return error?.status === 401 ? 'login.invalidToken' : errorMessageKey(error);
}

/** The original text of an error, for people who need the exact cause. */
export function errorDetail(error) {
  return error instanceof Error ? error.message : String(error ?? '');
}
