import { useState } from 'react';
import { api, ApiClientError } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { Button } from '@/components/ui/button';
import { PartFailed } from '@/components/ui/load-state';
import { Notice } from '@/components/ui/notice';
import { eventLines, findManifest, parseBundle } from '@/implement/transcript-bundle';
import { describeEvents, totalTokens, type ContentBlock } from '@/implement/transcript-event';

async function loadLog(stageId: string) {
  let response: Response;
  try {
    response = await api.getStageTraceStream(stageId);
  } catch (err) {
    if (err instanceof ApiClientError && err.status === 404) return null;
    throw err;
  }
  if (!response.body) throw new Error('The response had no body.');
  const lines = await parseBundle(response.body);
  return { manifest: findManifest(lines), events: describeEvents(eventLines(lines)) };
}

/** What an agent did, step by step. It loads on request: a log can be very long. */
export function AgentLog({ stageId }: { stageId: string }) {
  const [open, setOpen] = useState(false);
  if (open) return <LoadedLog stageId={stageId} />;
  return (
    <Button variant="secondary" size="touch" onClick={() => setOpen(true)}>
      Show the agent&apos;s log
    </Button>
  );
}

function LoadedLog({ stageId }: { stageId: string }) {
  const log = useAsync(() => loadLog(stageId), [stageId]);
  if (log.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the agent&apos;s log…
      </p>
    );
  }
  if (log.status === 'error') return <PartFailed what="The agent's log" error={log.error} />;
  if (log.data === null) return <p>The agent hasn&apos;t uploaded a log for this step.</p>;

  const { manifest, events } = log.data;
  const tokens = totalTokens(events);
  return (
    <div className="space-y-4">
      {manifest?.agent_failed && (
        <Notice tone="failed">
          The agent failed. {manifest.agent_failure_reason || 'It gave no reason.'}
        </Notice>
      )}
      <p className="text-small text-muted">
        {[
          manifest?.agent,
          manifest?.model,
          `${events.length} entries`,
          tokens !== null && `${tokens.toLocaleString()} tokens`,
        ]
          .filter(Boolean)
          .join(', ')}
      </p>
      <ol>
        {events.map((event) => (
          <li key={event.id} id={event.id} className="border-line space-y-2 border-t py-3">
            <p className="text-small text-muted">
              {event.label}
              {event.detail && `, ${event.detail}`}
            </p>
            {event.blocks?.map((block, i) => (
              <Block key={i} block={block} />
            ))}
            {/* An entry with nothing readable still shows what it held. */}
            {!event.blocks?.length && event.raw != null && (
              <Folded label="Raw entry" text={asText(event.raw)} />
            )}
          </li>
        ))}
      </ol>
    </div>
  );
}

function Block({ block }: { block: ContentBlock }) {
  switch (block.kind) {
    case 'text':
      return <p className="break-words whitespace-pre-wrap">{block.text}</p>;
    case 'tool_use':
      return <Folded label={toolLabel(block.name, block.input)} text={asText(block.input)} />;
    case 'tool_result':
      // A failure stays open, so it can't be missed while skimming.
      return (
        <Folded
          label={block.isError ? '✕ The tool failed' : 'Result'}
          text={asText(block.content)}
          open={block.isError}
        />
      );
    case 'unknown':
      return <Folded label="Entry of an unknown kind" text={asText(block.raw)} />;
  }
}

function Folded({ label, text, open = false }: { label: string; text: string; open?: boolean }) {
  return (
    <details open={open}>
      <summary
        className={`text-code focus-visible:outline-ink min-h-11 cursor-pointer py-2.5 font-mono break-all focus-visible:outline-2 ${open ? 'text-failed' : 'text-muted'}`}
      >
        {label}
      </summary>
      <pre
        tabIndex={0}
        className="bg-surface text-code max-h-96 overflow-auto rounded-lg p-4 font-mono break-words whitespace-pre-wrap"
      >
        {text}
      </pre>
    </details>
  );
}

function toolLabel(name: string, input: unknown): string {
  if (typeof input === 'object' && input !== null) {
    const fields = input as Record<string, unknown>;
    for (const key of ['command', 'file_path', 'path', 'query', 'pattern']) {
      const value = fields[key];
      if (typeof value === 'string' && value) {
        return `${name}: ${value.length > 80 ? `${value.slice(0, 79)}…` : value}`;
      }
    }
  }
  return name;
}

function asText(value: unknown): string {
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value, null, 2) ?? String(value);
  } catch {
    return String(value);
  }
}
