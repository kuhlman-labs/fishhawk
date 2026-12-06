/*
 * Agent stream-json shape adapter (#218, Antigravity #6097, coalescing #6134).
 *
 * Each captured event's `data` is the verbatim JSON line the agent
 * runtime emitted:
 *
 *   - Claude Code: `{type, subtype?, message?, ...}` where `message`
 *     carries content blocks (`text`, `tool_use`, `tool_result`).
 *   - Antigravity (`agy 1.5.25`): `{event: "init" | "step_update" | "result", ...}`
 *     with nested `init`, `step_update`, or `result` objects.
 *
 * `describeEvent` projects one of those records onto a small
 * UI-ready shape — "what kind of turn is this, and what's the
 * shape of its body" — so the renderer is a simple switch over
 * known kinds and a default branch that surfaces the rest as raw.
 *
 * `describeEvents` projects an ordered slice of bundle lines,
 * coalescing consecutive Antigravity `step_update` `agent_response`
 * `text_delta` lines that share a `step_index` into a single
 * Assistant turn (preserving final usage and duration from the
 * `DONE` event).
 */

import type { BundleLine } from './transcript-bundle';

export type EventRole = 'system' | 'user' | 'assistant' | 'result' | 'stderr' | 'other';

export type ContentBlock =
  | { kind: 'text'; text: string }
  | { kind: 'tool_use'; id: string; name: string; input: unknown }
  | {
      kind: 'tool_result';
      tool_use_id: string;
      isError: boolean;
      content: string | unknown;
    }
  | { kind: 'unknown'; raw: unknown };

export interface DescribedEvent {
  /** Stable id for deep-linking to a specific turn (`#turn-<n>`). */
  id: string;
  seq: number;
  ts: string;
  role: EventRole;
  /** Short human label (`Assistant`, `Tool: Bash`, `result · success`, …). */
  label: string;
  /** Optional structured content blocks for assistant / user turns. */
  blocks?: ContentBlock[];
  /** Optional inline detail (token usage, error reason). */
  detail?: string;
  /** Verbatim payload — fed into the "show raw" disclosure. */
  raw: unknown;
}

interface ClaudeMessageContent {
  type?: string;
  text?: string;
  id?: string;
  name?: string;
  input?: unknown;
  tool_use_id?: string;
  is_error?: boolean;
  content?: string | unknown;
}

interface ClaudeMessage {
  role?: string;
  content?: ClaudeMessageContent[] | string;
  stop_reason?: string;
}

interface ClaudeUsage {
  input_tokens?: number;
  output_tokens?: number;
}

interface ClaudeRecord {
  type?: string;
  subtype?: string;
  message?: ClaudeMessage;
  result?: string;
  is_error?: boolean;
  num_turns?: number;
  total_cost_usd?: number;
  usage?: ClaudeUsage;
  text?: string;
}

interface AntigravityUsage {
  input_tokens?: number;
  output_tokens?: number;
  thinking_tokens?: number;
  cache_read_tokens?: number;
  total_tokens?: number;
}

interface AntigravityInit {
  model?: string;
  cwd?: string;
  permission_mode?: string;
  tools?: string[];
}

interface AntigravityToolError {
  type?: string;
  message?: string;
}

interface AntigravityToolInfo {
  name?: string;
  parameters?: unknown;
  output?: string | unknown;
  error?: AntigravityToolError | string;
}

interface AntigravityStepUpdate {
  conversation_id?: string;
  step_index?: number;
  state?: string;
  step_type?: string;
  text_delta?: string;
  text?: string;
  tool_name?: string;
  tool_info?: AntigravityToolInfo;
  duration_seconds?: number;
  usage?: AntigravityUsage;
}

interface AntigravityResult {
  conversation_id?: string;
  status?: string;
  response?: string;
  error?: string;
  duration_seconds?: number;
  num_turns?: number;
  structured_output?: unknown;
  usage?: AntigravityUsage;
}

interface AntigravityRecord {
  event?: string;
  conversation_id?: string;
  init?: AntigravityInit;
  step_update?: AntigravityStepUpdate;
  result?: AntigravityResult;
}

function isAntigravityRecord(line: BundleLine): line is BundleLine & { data: AntigravityRecord } {
  if (!line.data || typeof line.data !== 'object') return false;
  const rec = line.data as AntigravityRecord;
  if (rec.event === 'init' || rec.event === 'step_update') return true;
  if (rec.event === 'result' && rec.result != null && typeof rec.result === 'object') return true;
  if (line.kind === 'init' && rec.init != null && typeof rec.init === 'object') return true;
  if (
    line.kind === 'step_update' &&
    rec.step_update != null &&
    typeof rec.step_update === 'object'
  ) {
    return true;
  }
  return false;
}

function isAntigravityAgentResponseLine(
  line: BundleLine,
): line is BundleLine & { data: AntigravityRecord & { step_update: AntigravityStepUpdate } } {
  if (!isAntigravityRecord(line)) return false;
  const kind = line.data.event ?? (line.data.step_update ? 'step_update' : undefined);
  if (kind !== 'step_update') return false;
  const step = line.data.step_update;
  return (
    step != null &&
    step.step_type === 'agent_response' &&
    typeof step.step_index === 'number' &&
    Number.isFinite(step.step_index)
  );
}

function antigravityConversationId(data: AntigravityRecord): string | undefined {
  return data.step_update?.conversation_id ?? data.conversation_id;
}

/**
 * Projects an ordered slice of transcript bundle lines into UI-ready events,
 * coalescing consecutive Antigravity `step_update` `agent_response` events
 * sharing the same `step_index` (and `conversation_id`, when present) into a
 * single `Assistant` entry (#6134).
 */
export function describeEvents(lines: BundleLine[]): DescribedEvent[] {
  const out: DescribedEvent[] = [];

  for (let i = 0; i < lines.length;) {
    const first = lines[i];
    if (!first || !isAntigravityAgentResponseLine(first)) {
      if (first) out.push(describeEvent(first));
      i++;
      continue;
    }

    const stepIndex = first.data.step_update.step_index;
    const convId = antigravityConversationId(first.data);
    const group: Array<
      BundleLine & { data: AntigravityRecord & { step_update: AntigravityStepUpdate } }
    > = [first];
    i++;

    while (i < lines.length) {
      const prev = group[group.length - 1];
      if ((prev?.data.step_update.state ?? '').toUpperCase() === 'DONE') {
        break;
      }
      const next = lines[i];
      if (
        !next ||
        !isAntigravityAgentResponseLine(next) ||
        next.data.step_update.step_index !== stepIndex ||
        antigravityConversationId(next.data) !== convId
      ) {
        break;
      }
      group.push(next);
      i++;
    }

    if (group.length === 1) {
      out.push(describeEvent(first));
      continue;
    }

    out.push(describeCoalescedAntigravityAgentResponse(group));
  }

  return out;
}

function describeCoalescedAntigravityAgentResponse(
  group: Array<BundleLine & { data: AntigravityRecord & { step_update: AntigravityStepUpdate } }>,
): DescribedEvent {
  const first = group[0]!;
  const last = group[group.length - 1]!;

  let deltaText = '';
  let lastFullText: string | undefined;
  let lastUsage: AntigravityUsage | undefined;
  let lastDuration: number | undefined;

  for (const item of group) {
    const step = item.data.step_update;
    if (typeof step.text_delta === 'string') {
      deltaText += step.text_delta;
    } else if (typeof step.text === 'string' && step.text.length > 0) {
      lastFullText = step.text;
    }
    if (step.usage) {
      lastUsage = step.usage;
    }
    if (typeof step.duration_seconds === 'number' && Number.isFinite(step.duration_seconds)) {
      lastDuration = step.duration_seconds;
    }
  }

  const combinedText =
    deltaText.length > 0
      ? lastFullText && lastFullText.length >= deltaText.length
        ? lastFullText
        : deltaText
      : (lastFullText ?? '');

  const usageDetail = formatAntigravityUsage(lastUsage);
  const durationDetail = formatDuration(lastDuration);
  const detailParts = [usageDetail, durationDetail].filter(Boolean);

  const coalescedStep: AntigravityStepUpdate = {
    ...last.data.step_update,
    ...(combinedText.length > 0 ? { text_delta: combinedText } : {}),
    ...(lastUsage ? { usage: lastUsage } : {}),
    ...(lastDuration !== undefined ? { duration_seconds: lastDuration } : {}),
  };

  const raw: AntigravityRecord = {
    ...last.data,
    event: last.data.event ?? 'step_update',
    step_update: coalescedStep,
  };

  return {
    id: `turn-${first.seq}`,
    seq: first.seq,
    ts: first.ts,
    role: 'assistant',
    label: 'Assistant',
    blocks: combinedText.length > 0 ? [{ kind: 'text', text: combinedText }] : undefined,
    detail: detailParts.length > 0 ? detailParts.join(' · ') : undefined,
    raw,
  };
}

export function describeEvent(line: BundleLine): DescribedEvent {
  const id = `turn-${line.seq}`;
  const base = { id, seq: line.seq, ts: line.ts, raw: line.data ?? line.unparsed };

  if (line.kind === 'unparsed') {
    return {
      ...base,
      role: 'other',
      label: 'Unparsed line',
      detail: truncate(line.unparsed?.raw ?? '', 80),
    };
  }

  if (line.kind === 'stderr') {
    return {
      ...base,
      role: 'stderr',
      label: 'stderr',
      detail: pickStderr(line.data),
    };
  }

  if (line.kind === 'raw') {
    const text = pickRawText(line.data);
    return {
      ...base,
      role: 'other',
      label: 'raw',
      detail: text ? truncate(text, 80) : undefined,
    };
  }

  if (isAntigravityRecord(line)) {
    return describeAntigravityEvent(base, line.data);
  }

  // Stream-json kinds use `type[.subtype]` — see runner's
  // claudecode adapter. The bundle line's `data` is the verbatim
  // stream-json record.
  const data = (line.data ?? {}) as ClaudeRecord;
  const major = line.kind.split('.')[0] ?? line.kind;

  switch (major) {
    case 'system':
      return {
        ...base,
        role: 'system',
        label: line.kind === 'system.init' ? 'Session started' : line.kind,
      };

    case 'user':
      return {
        ...base,
        role: 'user',
        label: 'User',
        blocks: extractBlocks(data.message),
      };

    case 'assistant': {
      const usage = data.message ? null : data.usage;
      const detail = formatUsage(data.usage ?? usage);
      return {
        ...base,
        role: 'assistant',
        label: 'Assistant',
        blocks: extractBlocks(data.message),
        detail,
      };
    }

    case 'result': {
      const ok = !data.is_error && line.kind !== 'result.error';
      const cost =
        typeof data.total_cost_usd === 'number' ? `$${data.total_cost_usd.toFixed(4)}` : undefined;
      const turns =
        typeof data.num_turns === 'number'
          ? `${data.num_turns} turn${data.num_turns === 1 ? '' : 's'}`
          : undefined;
      const parts = [ok ? 'success' : 'error', turns, cost].filter(Boolean);
      return {
        ...base,
        role: 'result',
        label: 'Result',
        detail: parts.join(' · '),
      };
    }

    default:
      return {
        ...base,
        role: 'other',
        label: line.kind,
      };
  }
}

function describeAntigravityEvent(
  base: Pick<DescribedEvent, 'id' | 'seq' | 'ts' | 'raw'>,
  data: AntigravityRecord,
): DescribedEvent {
  const kind = data.event ?? (data.init ? 'init' : data.step_update ? 'step_update' : 'result');

  switch (kind) {
    case 'init': {
      const init = data.init;
      const parts = [
        init?.model,
        init?.cwd,
        init?.permission_mode ? `mode: ${init.permission_mode}` : undefined,
      ].filter(Boolean);
      return {
        ...base,
        role: 'system',
        label: 'Session started',
        detail: parts.length > 0 ? parts.join(' · ') : undefined,
      };
    }

    case 'step_update':
      return describeAntigravityStepUpdate(base, data.step_update);

    case 'result': {
      const res = data.result ?? {};
      const status = (res.status || (res.error ? 'ERROR' : 'SUCCESS')).toUpperCase();
      const turns =
        typeof res.num_turns === 'number'
          ? `${res.num_turns} turn${res.num_turns === 1 ? '' : 's'}`
          : undefined;
      const usage = formatAntigravityUsage(res.usage);
      const duration = formatDuration(res.duration_seconds);
      const errText = res.error ? truncate(res.error, 200) : undefined;
      const parts = [turns, usage, duration, errText].filter(Boolean);
      return {
        ...base,
        role: 'result',
        label: `result · ${status}`,
        detail: parts.length > 0 ? parts.join(' · ') : undefined,
      };
    }

    default:
      return {
        ...base,
        role: 'other',
        label: kind,
      };
  }
}

function describeAntigravityStepUpdate(
  base: Pick<DescribedEvent, 'id' | 'seq' | 'ts' | 'raw'>,
  step: AntigravityStepUpdate | undefined,
): DescribedEvent {
  if (!step) {
    return {
      ...base,
      role: 'system',
      label: 'step_update',
    };
  }

  const duration = formatDuration(step.duration_seconds);
  const usage = formatAntigravityUsage(step.usage);

  switch (step.step_type) {
    case 'user_input': {
      const text = step.text_delta ?? step.text;
      return {
        ...base,
        role: 'user',
        label: 'User',
        blocks: typeof text === 'string' && text.length > 0 ? [{ kind: 'text', text }] : undefined,
      };
    }

    case 'agent_response': {
      const text = step.text_delta ?? step.text;
      const detailParts = [usage, duration].filter(Boolean);
      return {
        ...base,
        role: 'assistant',
        label: 'Assistant',
        blocks: typeof text === 'string' && text.length > 0 ? [{ kind: 'text', text }] : undefined,
        detail: detailParts.length > 0 ? detailParts.join(' · ') : undefined,
      };
    }

    case 'tool': {
      const toolName = step.tool_name || step.tool_info?.name || '(unnamed)';
      const toolId = `step-${step.step_index ?? base.seq}`;
      const state = (step.state ?? '').toUpperCase();
      if (state === 'DONE' || state === 'ERROR') {
        const err = step.tool_info?.error;
        const isError = state === 'ERROR' || err != null;
        const errContent =
          typeof err === 'string'
            ? err
            : err && typeof err === 'object'
              ? (err.message ?? err)
              : '';
        const content = isError ? errContent : (step.tool_info?.output ?? '');
        const detailParts = [duration, usage].filter(Boolean);
        return {
          ...base,
          role: 'user',
          label: `Tool: ${toolName}`,
          blocks: [
            {
              kind: 'tool_result',
              tool_use_id: toolId,
              isError,
              content,
            },
          ],
          detail: detailParts.length > 0 ? detailParts.join(' · ') : undefined,
        };
      }
      return {
        ...base,
        role: 'assistant',
        label: 'Assistant',
        blocks: [
          {
            kind: 'tool_use',
            id: toolId,
            name: toolName,
            input: step.tool_info?.parameters ?? {},
          },
        ],
        detail: duration,
      };
    }

    case 'finish': {
      const parts = [step.state, duration, usage].filter(Boolean);
      return {
        ...base,
        role: 'system',
        label: 'Finish',
        detail: parts.length > 0 ? parts.join(' · ') : undefined,
      };
    }

    default: {
      const parts = [step.state, duration, usage].filter(Boolean);
      return {
        ...base,
        role: 'system',
        label: step.step_type ? `step · ${step.step_type}` : 'step_update',
        detail: parts.length > 0 ? parts.join(' · ') : undefined,
      };
    }
  }
}

function extractBlocks(message: ClaudeMessage | undefined): ContentBlock[] | undefined {
  if (!message) return undefined;
  const content = message.content;
  if (typeof content === 'string') {
    return [{ kind: 'text', text: content }];
  }
  if (!Array.isArray(content)) return undefined;
  return content.map(blockFromContent);
}

function blockFromContent(c: ClaudeMessageContent): ContentBlock {
  switch (c.type) {
    case 'text':
      return { kind: 'text', text: c.text ?? '' };
    case 'tool_use':
      return {
        kind: 'tool_use',
        id: c.id ?? '',
        name: c.name ?? '(unnamed)',
        input: c.input ?? {},
      };
    case 'tool_result':
      return {
        kind: 'tool_result',
        tool_use_id: c.tool_use_id ?? '',
        isError: c.is_error ?? false,
        content: c.content ?? '',
      };
    default:
      return { kind: 'unknown', raw: c };
  }
}

function pickStderr(data: unknown): string | undefined {
  if (!data || typeof data !== 'object') return undefined;
  const text = (data as { text?: string }).text;
  return typeof text === 'string' ? truncate(text, 200) : undefined;
}

function pickRawText(data: unknown): string | undefined {
  if (!data || typeof data !== 'object') return undefined;
  const text = (data as { text?: string }).text;
  return typeof text === 'string' ? text : undefined;
}

function formatUsage(usage: ClaudeUsage | undefined | null): string | undefined {
  if (!usage) return undefined;
  const totals: string[] = [];
  if (typeof usage.input_tokens === 'number') totals.push(`${usage.input_tokens} in`);
  if (typeof usage.output_tokens === 'number') totals.push(`${usage.output_tokens} out`);
  return totals.length > 0 ? totals.join(' / ') + ' tokens' : undefined;
}

function formatAntigravityUsage(usage: AntigravityUsage | undefined | null): string | undefined {
  if (!usage) return undefined;
  const totals: string[] = [];
  if (typeof usage.input_tokens === 'number') totals.push(`${usage.input_tokens} in`);
  if (typeof usage.output_tokens === 'number') totals.push(`${usage.output_tokens} out`);
  if (typeof usage.cache_read_tokens === 'number' && usage.cache_read_tokens > 0) {
    totals.push(`${usage.cache_read_tokens} cached`);
  }
  return totals.length > 0 ? totals.join(' / ') + ' tokens' : undefined;
}

function formatDuration(seconds: number | undefined): string | undefined {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds)) return undefined;
  return `${seconds.toFixed(1)}s`;
}

function truncate(s: string, max: number): string {
  return s.length > max ? `${s.slice(0, max - 1)}…` : s;
}

function sumAntigravityUsage(usage: AntigravityUsage): number {
  if (typeof usage.total_tokens === 'number') return usage.total_tokens;
  return (usage.input_tokens ?? 0) + (usage.output_tokens ?? 0) + (usage.cache_read_tokens ?? 0);
}

/** Sums input + output tokens across a parsed bundle's events. */
export function totalTokens(events: DescribedEvent[]): number | null {
  let claudeTotal = 0;
  let sawClaude = false;
  let agyResultTotal: number | null = null;
  let agyStepTotal = 0;
  let sawAgyStep = false;

  for (const e of events) {
    const raw = e.raw;
    if (!raw || typeof raw !== 'object') continue;

    const claudeUsage = (raw as ClaudeRecord).usage;
    if (claudeUsage) {
      claudeTotal += (claudeUsage.input_tokens ?? 0) + (claudeUsage.output_tokens ?? 0);
      sawClaude = true;
      continue;
    }

    const agy = raw as AntigravityRecord;
    if (agy.event === 'result' && agy.result?.usage) {
      agyResultTotal = sumAntigravityUsage(agy.result.usage);
    } else if (agy.event === 'step_update' && agy.step_update?.usage) {
      agyStepTotal += sumAntigravityUsage(agy.step_update.usage);
      sawAgyStep = true;
    }
  }

  if (sawClaude) return claudeTotal;
  if (agyResultTotal !== null) return agyResultTotal;
  if (sawAgyStep) return agyStepTotal;
  return null;
}
