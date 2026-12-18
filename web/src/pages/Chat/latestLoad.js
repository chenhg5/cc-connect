// Tracks which session load is the latest one. Each load (route change,
// drawer pick, /new) takes a token; a response is applied only while its
// token is still the newest, so a late response for an older selection
// cannot overwrite a newer one.
export function createLatestLoadGuard() {
  let latest = 0;
  return {
    begin() {
      latest += 1;
      return latest;
    },
    isCurrent(token) {
      return token === latest;
    },
  };
}

// Runs load() under a new token and passes the result to apply() only if no
// newer load started meanwhile. Returns true when the result was applied.
export async function runLatestLoad(guard, load, apply) {
  const token = guard.begin();
  const result = await load();
  if (!guard.isCurrent(token)) return false;
  apply(result);
  return true;
}
