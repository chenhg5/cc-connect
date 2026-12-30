import { useLayoutEffect, useRef } from 'react';
import { cn } from '@/lib/utils';

const SLIDE_MS = 220;
/** Where the marker of each group was when it was last removed. */
const left = new Map<string, { rect: DOMRect; at: number }>();

/**
 * The background of the selected item in a tab list or a navigation. Render it only in that item, which needs
 * `relative isolate`. When another item of the same group is selected, it slides over from the old one.
 * It is an ordinary background otherwise, so nothing has to be measured when the page scrolls or changes size.
 */
export function Marker({ group, className }: { group: string; className?: string }) {
  const ref = useRef<HTMLSpanElement>(null);

  useLayoutEffect(() => {
    const marker = ref.current!;
    const from = left.get(group);
    const to = marker.getBoundingClientRect();
    left.delete(group);
    const sameMoment = from && performance.now() - from.at < 100;
    // One of them is hidden: the sidebar and the tab bar are both on the page, and only one of them shows.
    const visible = to.width > 0 && from && from.rect.width > 0;
    const reduced = matchMedia('(prefers-reduced-motion: reduce)');
    let slide: Animation | undefined;
    // The setting can change while it moves.
    const stop = () => slide?.cancel();
    if (sameMoment && visible && !reduced.matches) {
      reduced.addEventListener('change', stop);
      slide = marker.animate(
        [
          { transform: `translate(${from.rect.left - to.left}px, ${from.rect.top - to.top}px)`, width: `${from.rect.width}px`, height: `${from.rect.height}px` },
          { transform: 'none', width: `${to.width}px`, height: `${to.height}px` },
        ],
        { duration: SLIDE_MS, easing: 'cubic-bezier(0.3, 0.9, 0.3, 1)' },
      );
    }
    return () => {
      reduced.removeEventListener('change', stop);
      left.set(group, { rect: marker.getBoundingClientRect(), at: performance.now() });
    };
  }, [group]);

  return <span ref={ref} aria-hidden="true" className={cn('absolute inset-0 -z-10 rounded-[inherit]', className ?? 'bg-selected')} />;
}
