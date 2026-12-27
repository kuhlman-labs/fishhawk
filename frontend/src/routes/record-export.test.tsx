import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { RecordExport } from './record-export';

const clicks: HTMLAnchorElement[] = [];
const revokeObjectURL = vi.fn();

beforeEach(() => {
  clicks.length = 0;
  revokeObjectURL.mockClear();
  // jsdom has neither of these.
  vi.stubGlobal(
    'URL',
    Object.assign(URL, { createObjectURL: vi.fn(() => 'blob:stub'), revokeObjectURL }),
  );
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicks.push(this);
  });
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function stub(status = 200, headers: Record<string, string> = {}, body = '{}') {
  const mock = vi.fn<(url: string) => Promise<Response>>(
    async () => new Response(body, { status, headers }),
  );
  vi.stubGlobal('fetch', mock);
  return mock;
}
function open(path = '/record/export?repo=acme/app') {
  render(
    <MemoryRouter initialEntries={[path]}>
      <RecordExport />
    </MemoryRouter>,
  );
}
const download = () => fireEvent.click(screen.getByRole('button', { name: 'Download' }));
const COMPLETE = { 'X-Fishhawk-Export-Complete': 'true' };

describe('/record/export', () => {
  it('saves the full record of the repository and releases the file', async () => {
    const mock = stub(200, COMPLETE);
    open();
    download();
    expect(await screen.findByText('Downloaded everything that matched.')).toBeInTheDocument();
    expect(String(mock.mock.calls[0][0])).toBe('/v0/audit/export?repo=acme%2Fapp&limit=50');
    expect(clicks[0].download).toBe('fishhawk-audit-export-acme-app.json');
    expect(clicks[0].href).toBe('blob:stub');
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:stub');
  });

  it.each([
    ['Spreadsheet (CSV)', '/v0/audit/export.csv'],
    ['Report of changes (Markdown)', '/v0/reports/agent-changes.md'],
    ['Report of changes (JSON)', '/v0/reports/agent-changes'],
  ])('downloads %s, with the name the server gives', async (label, path) => {
    const mock = stub(200, { ...COMPLETE, 'Content-Disposition': 'attachment; filename="x.y"' });
    open('/record/export');
    fireEvent.click(screen.getByRole('radio', { name: new RegExp(label.replace(/[()]/g, '.')) }));
    download();
    await waitFor(() => expect(clicks).toHaveLength(1));
    expect(String(mock.mock.calls[0][0])).toBe(`${path}?limit=50`);
    expect(clicks[0].download).toBe('x.y');
  });

  it('sends whole days in the reader’s time, and refuses them backwards', async () => {
    const mock = stub(200, COMPLETE);
    open('/record/export');
    const [from, to] = [
      screen.getByLabelText(/on or after/),
      screen.getByLabelText(/on or before/),
    ];
    fireEvent.change(from, { target: { value: '2026-12-05' } });
    fireEvent.change(to, { target: { value: '2026-12-04' } });
    expect(screen.getByRole('button', { name: 'Download' })).toBeDisabled();
    expect(screen.getByText('The first date is after the second.')).toBeInTheDocument();
    fireEvent.change(to, { target: { value: '2026-12-05' } });
    download();
    await waitFor(() => expect(mock).toHaveBeenCalled());
    const query = new URL(String(mock.mock.calls[0][0]), 'http://x').searchParams;
    expect(query.get('from')).toBe(new Date(2026, 11, 5).toISOString());
    expect(query.get('to')).toBe(new Date(2026, 11, 5, 23, 59, 59, 999).toISOString());
  });

  it('says a file is partial and offers the next part', async () => {
    const mock = stub(200, {
      'X-Fishhawk-Export-Complete': 'false',
      'X-Fishhawk-Export-Next-Cursor': 'c2',
    });
    open();
    download();
    expect(await screen.findByText(/Older work isn't in this file/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Download part 2' }));
    await waitFor(() => expect(clicks).toHaveLength(2));
    expect(String(mock.mock.calls[1][0])).toContain('cursor=c2');
    expect(clicks[1].download).toBe('fishhawk-audit-export-acme-app-part-2.json');
  });

  it('treats a file without the completeness header as incomplete', async () => {
    stub();
    open();
    download();
    expect(await screen.findByRole('alert')).toHaveTextContent('Treat it as incomplete');
  });

  it.each([
    [
      '{"error":{"code":"insufficient_scope","message":"m","details":{"required_scope":"read:x"}}}',
      'read:x',
    ],
    ['{"error":"insufficient_scope","details":{"required_scope":"read:x"}}', 'read:x'],
    ['{"error":{"code":"insufficient_scope","message":"m"}}', 'read:audit-export'],
  ])('names the missing permission from %s', async (body, scope) => {
    stub(403, {}, body);
    open();
    download();
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent(`You need the permission ${scope}`);
    expect(alert).toHaveTextContent('Sign in with an account or token that has it');
    expect(clicks).toHaveLength(0);
  });

  it('says that only a person can export', async () => {
    stub(403, {}, '{"error":{"code":"audit_export_requires_human","message":"m"}}');
    open();
    download();
    expect(await screen.findByRole('alert')).toHaveTextContent('Only a person can export');
  });

  it('shows any other failure without calling it a missing permission', async () => {
    stub(503, {}, '{"error":{"code":"audit_unavailable","message":"audit store down"}}');
    open();
    download();
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent("The download didn't finish");
    expect(alert).toHaveTextContent('audit store down');
    expect(alert).not.toHaveTextContent('permission');
  });
});
