/**
 * True while an input method (Chinese, Japanese, Korean) is still composing, when
 * Enter picks a candidate. Safari reports that key press with keyCode 229 instead.
 */
export function isComposing(event) {
  const native = event.nativeEvent ?? event;
  return Boolean(native.isComposing) || native.keyCode === 229;
}
