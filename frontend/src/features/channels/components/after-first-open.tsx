import { useEffect, useState, type ReactNode } from 'react';

// Defer initial work, not the close transition: after the first open the form
// stays mounted so its existing cancel/reset and unsaved-draft semantics apply.
export function AfterFirstOpen({ open, children }: { open: boolean; children: ReactNode }) {
  const [visited, setVisited] = useState(open);
  useEffect(() => {
    if (open) setVisited(true);
  }, [open]);
  return open || visited ? children : null;
}
