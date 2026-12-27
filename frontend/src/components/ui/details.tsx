import { useEffect, useRef, type ReactNode } from 'react';
import { useLocation } from 'react-router';

/*
 * Supporting detail that starts folded. Never put a known failure, risk or gap
 * in one, and never put one inside another. With an `id`, a link to #id opens it.
 */
export function Details({
  label,
  id,
  children,
}: {
  label: ReactNode;
  id?: string;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDetailsElement>(null);
  const { hash } = useLocation();
  useEffect(() => {
    if (!id || hash !== `#${id}` || !ref.current) return;
    ref.current.open = true;
    ref.current.scrollIntoView?.({ block: 'start' });
  }, [hash, id]);
  return (
    <details ref={ref} id={id} className="border-line border-t">
      <summary className="focus-visible:outline-ink min-h-11 cursor-pointer py-3 focus-visible:outline-2 focus-visible:outline-offset-3">
        {label}
      </summary>
      <div className="space-y-4 pb-6">{children}</div>
    </details>
  );
}
