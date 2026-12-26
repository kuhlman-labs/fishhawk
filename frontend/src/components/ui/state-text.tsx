import { TONE_CLASS, type StateLabel } from '@/lib/state-labels';

export function StateText({ state }: { state: StateLabel }) {
  return (
    <span className={TONE_CLASS[state.tone]}>
      {state.mark && <span aria-hidden>{state.mark} </span>}
      {state.label}
    </span>
  );
}
