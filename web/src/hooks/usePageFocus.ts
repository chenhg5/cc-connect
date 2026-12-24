import { useEffect, useRef } from 'react';
import { useLocation, useNavigationType } from 'react-router-dom';

/**
 * Moves the focus to the title of a newly opened page, also after Back and Forward. A screen reader then says
 * where you are, and Tab goes on in the page instead of the navigation. Loading a page again, or changing only
 * the part of the address after `?` or `#`, leaves the focus alone.
 */
export function usePageFocus() {
  const { pathname } = useLocation();
  const type = useNavigationType();
  const last = useRef(pathname);

  useEffect(() => {
    if (last.current === pathname) return;
    last.current = pathname;
    // An old address that leads to its new one isn't a step that someone took.
    if (type === 'REPLACE') return;
    const main = document.querySelector('main');
    // The page may have put it in a field already, and links that work like tabs keep it.
    if (main?.contains(document.activeElement) && document.activeElement?.matches('input, textarea, nav a')) return;
    main?.querySelector('h1')?.focus({ preventScroll: true });
  }, [pathname, type]);
}
