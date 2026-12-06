import { describe, expect, it } from 'vitest';
import { describeEvent, describeEvents, totalTokens } from './transcript-event';
import type { BundleLine } from './transcript-bundle';

function line(over: Partial<BundleLine> & { kind: string }): BundleLine {
  return { seq: 1, ts: '2026-05-07T12:00:00Z', ...over };
}

describe('describeEvent', () => {
  it('renders system.init with a friendly label', () => {
    const got = describeEvent(line({ kind: 'system.init', data: {} }));
    expect(got.role).toBe('system');
    expect(got.label).toBe('Session started');
  });

  it('renders an assistant turn with text + tool_use blocks', () => {
    const got = describeEvent(
      line({
        kind: 'assistant',
        data: {
          type: 'assistant',
          message: {
            role: 'assistant',
            content: [
              { type: 'text', text: 'Reading the file' },
              {
                type: 'tool_use',
                id: 'tu_1',
                name: 'Read',
                input: { file_path: 'backend/main.go' },
              },
            ],
          },
        },
      }),
    );
    expect(got.role).toBe('assistant');
    expect(got.label).toBe('Assistant');
    expect(got.blocks).toHaveLength(2);
    expect(got.blocks?.[0]).toMatchObject({ kind: 'text', text: 'Reading the file' });
    expect(got.blocks?.[1]).toMatchObject({ kind: 'tool_use', name: 'Read' });
  });

  it('flattens a string-shaped message content into a single text block', () => {
    const got = describeEvent(
      line({
        kind: 'assistant',
        data: {
          type: 'assistant',
          message: { role: 'assistant', content: 'plain answer' },
        },
      }),
    );
    expect(got.blocks).toEqual([{ kind: 'text', text: 'plain answer' }]);
  });

  it('renders a user tool_result block', () => {
    const got = describeEvent(
      line({
        kind: 'user',
        data: {
          type: 'user',
          message: {
            role: 'user',
            content: [
              {
                type: 'tool_result',
                tool_use_id: 'tu_1',
                is_error: false,
                content: 'package main\n',
              },
            ],
          },
        },
      }),
    );
    expect(got.role).toBe('user');
    expect(got.blocks?.[0]).toMatchObject({
      kind: 'tool_result',
      tool_use_id: 'tu_1',
      isError: false,
      content: 'package main\n',
    });
  });

  it('renders result.success with cost and turns when provided', () => {
    const got = describeEvent(
      line({
        kind: 'result.success',
        data: { type: 'result', subtype: 'success', num_turns: 4, total_cost_usd: 0.0234 },
      }),
    );
    expect(got.role).toBe('result');
    expect(got.detail).toContain('success');
    expect(got.detail).toContain('4 turns');
    expect(got.detail).toContain('$0.0234');
  });

  it('renders result.error', () => {
    const got = describeEvent(
      line({ kind: 'result.error', data: { type: 'result', subtype: 'error', is_error: true } }),
    );
    expect(got.detail).toContain('error');
  });

  it('renders stderr with a truncated detail', () => {
    const got = describeEvent(line({ kind: 'stderr', data: { text: 'oops' } }));
    expect(got.role).toBe('stderr');
    expect(got.detail).toBe('oops');
  });

  it('renders raw with the verbatim text as detail', () => {
    const got = describeEvent(line({ kind: 'raw', data: { text: 'hello world' } }));
    expect(got.role).toBe('other');
    expect(got.detail).toBe('hello world');
  });

  it('renders unparsed lines defensively rather than crashing', () => {
    const got = describeEvent({
      seq: 9,
      ts: '',
      kind: 'unparsed',
      unparsed: { raw: 'garbage bytes' },
    });
    expect(got.label).toBe('Unparsed line');
    expect(got.detail).toBe('garbage bytes');
  });

  it('falls through to the raw kind for unknown stream-json types', () => {
    const got = describeEvent(line({ kind: 'something_new', data: {} }));
    expect(got.label).toBe('something_new');
    expect(got.role).toBe('other');
  });

  it('formats token usage on assistant turns', () => {
    const got = describeEvent(
      line({
        kind: 'assistant',
        data: { type: 'assistant', usage: { input_tokens: 1500, output_tokens: 200 } },
      }),
    );
    expect(got.detail).toBe('1500 in / 200 out tokens');
  });

  it('emits stable turn-<n> ids for deep-linking', () => {
    expect(describeEvent(line({ seq: 42, kind: 'assistant' })).id).toBe('turn-42');
  });
});

describe('totalTokens', () => {
  it('sums input + output tokens across described events that carry usage', () => {
    const events = [
      describeEvent(
        line({
          seq: 1,
          kind: 'assistant',
          data: { type: 'assistant', usage: { input_tokens: 100, output_tokens: 20 } },
        }),
      ),
      describeEvent(
        line({
          seq: 2,
          kind: 'assistant',
          data: { type: 'assistant', usage: { input_tokens: 50, output_tokens: 5 } },
        }),
      ),
    ];
    expect(totalTokens(events)).toBe(175);
  });

  it('returns null when no event carries a usage block', () => {
    const events = [describeEvent(line({ seq: 1, kind: 'system.init', data: {} }))];
    expect(totalTokens(events)).toBeNull();
  });

  it('uses cumulative Antigravity result.usage without double-counting step_update usage', () => {
    const events = [
      describeEvent(
        line({
          seq: 1,
          kind: 'step_update',
          data: {
            event: 'step_update',
            step_update: {
              step_index: 1,
              state: 'DONE',
              step_type: 'agent_response',
              text_delta: 'Working...',
              usage: { input_tokens: 100, output_tokens: 20, cache_read_tokens: 50 },
            },
          },
        }),
      ),
      describeEvent(
        line({
          seq: 2,
          kind: 'result',
          data: {
            event: 'result',
            result: {
              status: 'SUCCESS',
              num_turns: 2,
              usage: {
                input_tokens: 250,
                output_tokens: 60,
                thinking_tokens: 15,
                cache_read_tokens: 100,
                total_tokens: 410,
              },
            },
          },
        }),
      ),
    ];
    expect(totalTokens(events)).toBe(410);
  });

  it('falls back to summing Antigravity step_update usage when no result event exists', () => {
    const events = [
      describeEvent(
        line({
          seq: 1,
          kind: 'step_update',
          data: {
            event: 'step_update',
            step_update: {
              step_index: 1,
              state: 'DONE',
              step_type: 'agent_response',
              text_delta: 'Step 1',
              usage: { input_tokens: 100, output_tokens: 20, cache_read_tokens: 30 },
            },
          },
        }),
      ),
    ];
    expect(totalTokens(events)).toBe(150);
  });
});

describe('describeEvent (Antigravity stream-json)', () => {
  it('renders init with model, cwd, and permission mode', () => {
    const got = describeEvent(
      line({
        seq: 2,
        kind: 'init',
        data: {
          event: 'init',
          conversation_id: 'conv-1',
          init: {
            model: 'gemini-3.1-pro',
            cwd: '/workspace/repo',
            permission_mode: 'bypass',
          },
        },
      }),
    );
    expect(got.role).toBe('system');
    expect(got.label).toBe('Session started');
    expect(got.detail).toBe('gemini-3.1-pro · /workspace/repo · mode: bypass');
  });

  it('renders step_update user_input as a user turn', () => {
    const got = describeEvent(
      line({
        seq: 3,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 0,
            state: 'DONE',
            step_type: 'user_input',
            text_delta: 'Implement the fix',
          },
        },
      }),
    );
    expect(got.role).toBe('user');
    expect(got.label).toBe('User');
    expect(got.blocks).toEqual([{ kind: 'text', text: 'Implement the fix' }]);
  });

  it('renders step_update agent_response with text_delta, usage, and duration', () => {
    const got = describeEvent(
      line({
        seq: 4,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 1,
            state: 'DONE',
            step_type: 'agent_response',
            text_delta: 'Inspecting the package now.',
            duration_seconds: 1.45,
            usage: { input_tokens: 400, output_tokens: 35, cache_read_tokens: 120 },
          },
        },
      }),
    );
    expect(got.role).toBe('assistant');
    expect(got.label).toBe('Assistant');
    expect(got.blocks).toEqual([{ kind: 'text', text: 'Inspecting the package now.' }]);
    expect(got.detail).toBe('400 in / 35 out / 120 cached tokens · 1.4s');
  });

  it('renders step_update tool ACTIVE as tool_use and DONE/ERROR as tool_result', () => {
    const active = describeEvent(
      line({
        seq: 5,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 2,
            state: 'ACTIVE',
            step_type: 'tool',
            tool_name: 'read_file',
            tool_info: {
              name: 'read_file',
              parameters: { Path: '/workspace/repo/main.go' },
            },
          },
        },
      }),
    );
    expect(active.role).toBe('assistant');
    expect(active.blocks).toEqual([
      {
        kind: 'tool_use',
        id: 'step-2',
        name: 'read_file',
        input: { Path: '/workspace/repo/main.go' },
      },
    ]);

    const done = describeEvent(
      line({
        seq: 6,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 2,
            state: 'DONE',
            step_type: 'tool',
            tool_name: 'read_file',
            duration_seconds: 0.2,
            tool_info: {
              name: 'read_file',
              parameters: { Path: '/workspace/repo/main.go' },
              output: 'package main\n',
            },
          },
        },
      }),
    );
    expect(done.role).toBe('user');
    expect(done.label).toBe('Tool: read_file');
    expect(done.detail).toBe('0.2s');
    expect(done.blocks).toEqual([
      {
        kind: 'tool_result',
        tool_use_id: 'step-2',
        isError: false,
        content: 'package main\n',
      },
    ]);

    const failed = describeEvent(
      line({
        seq: 7,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 3,
            state: 'ERROR',
            step_type: 'tool',
            tool_name: 'run_command',
            tool_info: {
              name: 'run_command',
              error: { type: 'TOOL_ERROR', message: 'permission denied' },
            },
          },
        },
      }),
    );
    expect(failed.role).toBe('user');
    expect(failed.blocks).toEqual([
      {
        kind: 'tool_result',
        tool_use_id: 'step-3',
        isError: true,
        content: 'permission denied',
      },
    ]);
  });

  it('renders step_update finish as a concise system completion step', () => {
    const got = describeEvent(
      line({
        seq: 8,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 4,
            state: 'DONE',
            step_type: 'finish',
            duration_seconds: 0.5,
          },
        },
      }),
    );
    expect(got.role).toBe('system');
    expect(got.label).toBe('Finish');
    expect(got.detail).toBe('DONE · 0.5s');
  });

  it('renders Antigravity result SUCCESS and ERROR with turns, cumulative usage, and error', () => {
    const ok = describeEvent(
      line({
        seq: 9,
        kind: 'result',
        data: {
          event: 'result',
          result: {
            status: 'SUCCESS',
            num_turns: 3,
            duration_seconds: 12.4,
            usage: { input_tokens: 1200, output_tokens: 300, cache_read_tokens: 500 },
          },
        },
      }),
    );
    expect(ok.role).toBe('result');
    expect(ok.label).toBe('result · SUCCESS');
    expect(ok.detail).toBe('3 turns · 1200 in / 300 out / 500 cached tokens · 12.4s');

    const fail = describeEvent(
      line({
        seq: 10,
        kind: 'result',
        data: {
          event: 'result',
          result: {
            status: 'ERROR',
            num_turns: 0,
            error: 'conversation "missing" not found',
          },
        },
      }),
    );
    expect(fail.role).toBe('result');
    expect(fail.label).toBe('result · ERROR');
    expect(fail.detail).toContain('0 turns');
    expect(fail.detail).toContain('conversation "missing" not found');
  });
});

describe('describeEvents (Antigravity agent_response coalescing)', () => {
  it('coalesces consecutive ACTIVE text_delta and DONE events sharing a step_index', () => {
    const lines: BundleLine[] = [
      line({
        seq: 1,
        ts: '2026-12-06T12:00:00Z',
        kind: 'init',
        data: {
          event: 'init',
          conversation_id: 'conv-1',
          init: { model: 'gemini-4-hydrogen-low' },
        },
      }),
      line({
        seq: 2,
        ts: '2026-12-06T12:00:01Z',
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 5,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'Updated ',
          },
        },
      }),
      line({
        seq: 3,
        ts: '2026-12-06T12:00:02Z',
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 5,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'the handler ',
          },
        },
      }),
      line({
        seq: 4,
        ts: '2026-12-06T12:00:03Z',
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 5,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'and tests.',
          },
        },
      }),
      line({
        seq: 5,
        ts: '2026-12-06T12:00:04Z',
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 5,
            state: 'DONE',
            step_type: 'agent_response',
            duration_seconds: 2.3,
            usage: { input_tokens: 800, output_tokens: 45, cache_read_tokens: 200 },
          },
        },
      }),
    ];

    const events = describeEvents(lines);
    expect(events).toHaveLength(2);
    expect(events[0]?.label).toBe('Session started');

    const assistant = events[1]!;
    expect(assistant.id).toBe('turn-2');
    expect(assistant.seq).toBe(2);
    expect(assistant.ts).toBe('2026-12-06T12:00:01Z');
    expect(assistant.role).toBe('assistant');
    expect(assistant.label).toBe('Assistant');
    expect(assistant.blocks).toEqual([{ kind: 'text', text: 'Updated the handler and tests.' }]);
    expect(assistant.detail).toBe('800 in / 45 out / 200 cached tokens · 2.3s');
    expect(totalTokens(events)).toBe(1045);
  });

  it('keeps distinct step_index values, interleaved tool steps, and distinct conversations separate', () => {
    const lines: BundleLine[] = [
      line({
        seq: 1,
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 1,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'Checking ',
          },
        },
      }),
      line({
        seq: 2,
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 1,
            state: 'DONE',
            step_type: 'agent_response',
            text_delta: 'files.',
          },
        },
      }),
      line({
        seq: 3,
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 2,
            state: 'ACTIVE',
            step_type: 'tool',
            tool_name: 'read_file',
            tool_info: { name: 'read_file', parameters: { Path: 'a.go' } },
          },
        },
      }),
      line({
        seq: 4,
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-1',
          step_update: {
            step_index: 3,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'Done',
          },
        },
      }),
      line({
        seq: 5,
        kind: 'step_update',
        data: {
          event: 'step_update',
          conversation_id: 'conv-2',
          step_update: {
            step_index: 3,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'Other conv',
          },
        },
      }),
      line({
        seq: 6,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'No index 1',
          },
        },
      }),
      line({
        seq: 7,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'No index 2',
          },
        },
      }),
    ];

    const events = describeEvents(lines);
    expect(events).toHaveLength(6);
    expect(events[0]?.blocks).toEqual([{ kind: 'text', text: 'Checking files.' }]);
    expect(events[1]?.blocks?.[0]).toMatchObject({ kind: 'tool_use', name: 'read_file' });
    expect(events[2]?.blocks).toEqual([{ kind: 'text', text: 'Done' }]);
    expect(events[3]?.blocks).toEqual([{ kind: 'text', text: 'Other conv' }]);
    expect(events[4]?.blocks).toEqual([{ kind: 'text', text: 'No index 1' }]);
    expect(events[5]?.blocks).toEqual([{ kind: 'text', text: 'No index 2' }]);
  });

  it('uses full DONE text without duplicating prior deltas', () => {
    const lines: BundleLine[] = [
      line({
        seq: 1,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 2,
            state: 'ACTIVE',
            step_type: 'agent_response',
            text_delta: 'Hello ',
          },
        },
      }),
      line({
        seq: 2,
        kind: 'step_update',
        data: {
          event: 'step_update',
          step_update: {
            step_index: 2,
            state: 'DONE',
            step_type: 'agent_response',
            text: 'Hello world!',
            duration_seconds: 0.9,
          },
        },
      }),
    ];

    const events = describeEvents(lines);
    expect(events).toHaveLength(1);
    expect(events[0]?.blocks).toEqual([{ kind: 'text', text: 'Hello world!' }]);
    expect(events[0]?.detail).toBe('0.9s');
  });

  it('leaves non-Antigravity Claude streams unchanged', () => {
    const lines: BundleLine[] = [
      line({ seq: 1, kind: 'system.init', data: {} }),
      line({
        seq: 2,
        kind: 'assistant',
        data: { type: 'assistant', message: { role: 'assistant', content: 'First' } },
      }),
      line({
        seq: 3,
        kind: 'assistant',
        data: { type: 'assistant', message: { role: 'assistant', content: 'Second' } },
      }),
    ];

    expect(describeEvents(lines)).toEqual(lines.map(describeEvent));
  });
});
