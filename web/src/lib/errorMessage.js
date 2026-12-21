/**
 * Translation key that explains a failed request. The API client sets `status`
 * only when cc-connect itself answered; anything else means it wasn't reached.
 */
export function errorMessageKey(error) {
  return typeof error?.status === 'number' ? 'errors.server' : 'errors.unreachable';
}

export function loginErrorKey(error) {
  return error?.status === 401 ? 'login.invalidToken' : errorMessageKey(error);
}
