import type { ReactNode, TextareaHTMLAttributes } from 'react';
import { Link } from 'react-router';
import type { AttentionItem } from '@/api/types';
import { Notice } from '@/components/ui/notice';
import { PageTitle } from '@/components/ui/page-title';
import { cn } from '@/lib/cn';
import { waitedFor } from '@/lib/words';
import type { Failure } from './use-answer';

const FIELD =
  'mt-1 block w-full rounded-lg border border-control bg-page px-3 text-body text-ink focus-visible:outline-2 focus-visible:outline-offset-3 focus-visible:outline-ink disabled:opacity-60';

export function Question({
  title,
  item,
  children,
}: {
  title: string;
  item: AttentionItem;
  children?: ReactNode;
}) {
  const waited = waitedFor(item.since);
  return (
    <div className="space-y-3">
      <PageTitle>{title}</PageTitle>
      {children}
      <p className="text-small text-muted">
        {item.repo}
        {waited && `, waiting ${waited}`}
      </p>
    </div>
  );
}

/** Text here may come from an agent, so it is always rendered as text. */
export function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="border-line grid gap-x-4 border-t py-3 sm:grid-cols-[9rem_1fr]">
      <dt className="text-muted">{label}</dt>
      <dd className="break-words whitespace-pre-wrap">{children}</dd>
    </div>
  );
}

export function Evidence({ label, children }: { label: string; children: ReactNode }) {
  return (
    <section
      aria-label={label}
      className="bg-surface rounded-lg px-4 py-3 break-words whitespace-pre-wrap"
    >
      {children}
    </section>
  );
}

export function FailureNotice({ failure }: { failure: Failure | null }) {
  if (!failure) return null;
  return (
    <Notice tone="failed">
      {failure.message}
      {failure.code && <span className="text-code text-muted block font-mono">{failure.code}</span>}
    </Notice>
  );
}

export function TextArea({
  label,
  help,
  id,
  value,
  onChange,
  ...rest
}: {
  label: string;
  help?: string;
  id: string;
  value: string;
  onChange: (value: string) => void;
} & Omit<TextareaHTMLAttributes<HTMLTextAreaElement>, 'onChange' | 'value' | 'id'>) {
  return (
    <div>
      <label htmlFor={id}>{label}</label>
      <textarea
        id={id}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        rows={2}
        aria-describedby={help ? `${id}-help` : undefined}
        className={cn(FIELD, 'py-2')}
        {...rest}
      />
      {help && (
        <p id={`${id}-help`} className="text-small text-muted mt-2">
          {help}
        </p>
      )}
    </div>
  );
}

export function TextInput({
  label,
  id,
  value,
  onChange,
  disabled,
  autoFocus,
}: {
  label: string;
  id: string;
  value: string;
  onChange: (value: string) => void;
  disabled?: boolean;
  autoFocus?: boolean;
}) {
  return (
    <div>
      <label htmlFor={id}>{label}</label>
      <input
        id={id}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        disabled={disabled}
        autoFocus={autoFocus}
        autoComplete="off"
        className={cn(FIELD, 'min-h-11')}
      />
    </div>
  );
}

export function Select({
  label,
  id,
  value,
  onChange,
  disabled,
  options,
  placeholder,
}: {
  label: string;
  id: string;
  value: string;
  onChange: (value: string) => void;
  disabled?: boolean;
  options: readonly { value: string; label: string }[];
  placeholder: string;
}) {
  return (
    <div>
      <label htmlFor={id}>{label}</label>
      <select
        id={id}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        disabled={disabled}
        className={cn(FIELD, 'min-h-11')}
      >
        <option value="">{placeholder}</option>
        {options.map((option) => (
          <option key={option.value} value={option.value}>
            {option.label}
          </option>
        ))}
      </select>
    </div>
  );
}

/** The answers, then one line that says why they're off or what they do. */
export function Answers({
  submitting,
  hint,
  children,
}: {
  submitting: boolean;
  hint: string;
  children: ReactNode;
}) {
  return (
    <div className="flex flex-wrap items-center gap-3">
      {children}
      <span role="status" className="text-small text-muted">
        {submitting ? 'Recording your answer…' : hint}
      </span>
    </div>
  );
}

export function WorkLink({ item }: { item: AttentionItem }) {
  return (
    <p>
      <Link to={item.detail_path} className="text-muted underline underline-offset-4">
        Open the work behind this
      </Link>
    </p>
  );
}

export function CannotAnswer({ children }: { children: ReactNode }) {
  return (
    <div className="space-y-4">
      <PageTitle>This can&apos;t be answered here</PageTitle>
      <p>{children}</p>
    </div>
  );
}
