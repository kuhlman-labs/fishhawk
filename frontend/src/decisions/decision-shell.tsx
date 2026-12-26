import { Outlet } from 'react-router';
import { QuietFrame } from '@/components/quiet-frame';

export function DecisionShell() {
  return (
    <QuietFrame>
      <Outlet />
    </QuietFrame>
  );
}
