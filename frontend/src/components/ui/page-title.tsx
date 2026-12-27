import { useEffect, useRef, type ReactNode } from 'react';

/** The page's one h1. It takes focus when the page opens, so a screen reader starts there. */
export function PageTitle({ children }: { children: ReactNode }) {
  const ref = useRef<HTMLHeadingElement>(null);
  useEffect(() => ref.current?.focus({ preventScroll: true }), []);
  return (
    <h1
      ref={ref}
      tabIndex={-1}
      className="text-page-title-phone sm:text-page-title font-semibold tracking-tight text-balance outline-none"
    >
      {children}
    </h1>
  );
}
