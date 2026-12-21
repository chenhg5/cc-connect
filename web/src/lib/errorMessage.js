/**
 * Translation key that explains a failed request. The API client sets `status`
 * only when cc-connect itself answered; anything else means it wasn't reached.
 */
export function errorMessageKey(error) {
  return typeof error?.status === 'number' ? 'errors.server' : 'errors.unreachable';
}

/** Like errorMessageKey, for a request that changes something: a 4xx answer means the input was refused. */
export function actionErrorKey(error) {
  return error?.status >= 400 && error.status < 500 ? 'errors.rejected' : errorMessageKey(error);
}

export function loginErrorKey(error) {
  return error?.status === 401 ? 'login.invalidToken' : errorMessageKey(error);
}

/** The original text of an error, for people who need the exact cause. */
export function errorDetail(error) {
  return error instanceof Error ? error.message : String(error ?? '');
}
