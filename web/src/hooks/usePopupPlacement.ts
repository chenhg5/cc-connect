import { useLayoutEffect, type RefObject } from 'react';
import { placePopup } from '@/lib/listbox';

/**
 * Keeps an open popup next to its button while the window is resized or something scrolls. On a phone the
 * stylesheet puts it at the bottom edge instead.
 *
 * - `start` lines up the left edges and makes the popup at least as wide as the button.
 * - `end` lines up the right edges.
 */
export function usePopupPlacement(
  buttonRef: RefObject<HTMLElement | null>,
  popupRef: RefObject<HTMLElement | null>,
  open: boolean,
  align: 'start' | 'end' = 'start',
) {
  useLayoutEffect(() => {
    if (!open) return;
    const button = buttonRef.current;
    const popup = popupRef.current;
    if (!button || !popup) return;
    const place = () => {
      const { top, bottom, left, right, width } = button.getBoundingClientRect();
      if (align === 'start') popup.style.minWidth = `${width}px`;
      popup.style.maxHeight = '';
      const size = { width: popup.offsetWidth, height: popup.offsetHeight };
      const anchor = { top, bottom, left: align === 'start' ? left : right - size.width };
      const spot = placePopup(anchor, size, { width: innerWidth, height: innerHeight });
      popup.style.left = `${spot.left}px`;
      popup.style.top = `${spot.top}px`;
      if (spot.maxHeight < size.height) popup.style.maxHeight = `${spot.maxHeight}px`;
    };
    place();
    const onScroll = (e: Event) => { if (e.target !== popup) place(); };
    addEventListener('resize', place);
    addEventListener('scroll', onScroll, true);
    return () => {
      removeEventListener('resize', place);
      removeEventListener('scroll', onScroll, true);
    };
  }, [buttonRef, popupRef, open, align]);
}
