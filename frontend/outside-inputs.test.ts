// @vitest-environment node
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync } from 'node:fs';
import { readFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { describe, expect, it } from 'vitest';
import { outsideInputs } from './outside-inputs.ts';
import viteConfig from './vite.config.ts';

const root = path.resolve(import.meta.dirname, '..');
const refused = /Add it to frontend\/outside-inputs\.txt and to the ts filter/;

describe('files outside frontend/', () => {
  it.each([
    ['a relative path', '../README.md'],
    ['a path put together in code', import.meta.dirname + '/../docs/' + 'MVP_SPEC.md'],
    ['separate parts', path.join(root, 'backend', 'go.mod')],
    ['a neighbour of a listed file', path.join(root, 'docs/spec/workflow-v2.schema.json')],
    ['a folder below a listed one', path.join(root, 'testdata/wire/nested/a.json')],
    ['a file: URL', pathToFileURL(path.join(root, 'README.md'))],
  ])('refuses %s that is not listed', async (_, file) => {
    expect(() => readFileSync(file, 'utf8')).toThrow(refused);
    await expect((async () => readFile(file, 'utf8'))()).rejects.toThrow(refused);
  });

  it('refuses to list an outside folder', () => {
    expect(() => readdirSync(path.join(root, 'testdata/wire'))).toThrow(refused);
  });

  it('reads listed files, own files and files outside the repository', () => {
    expect(readFileSync('../testdata/wire/attention_list.json', 'utf8')).toContain('items');
    expect(readFileSync('package.json', 'utf8')).toContain('vitest');
    expect(() => readdirSync(path.parse(root).root)).not.toThrow();
  });

  it('refuses a link to an unlisted file', () => {
    const folder = mkdtempSync(path.join(tmpdir(), 'outside-inputs-'));
    try {
      const link = path.join(folder, 'link');
      symlinkSync(path.join(root, 'README.md'), link);
      expect(() => readFileSync(link)).toThrow(refused);
    } finally {
      rmSync(folder, { recursive: true });
    }
  });

  it('refuses an unlisted link to a listed file', () => {
    // Git ignores .cache/, so a stopped test leaves nothing to commit.
    mkdirSync(path.join(root, '.cache'), { recursive: true });
    const folder = mkdtempSync(path.join(root, '.cache/outside-inputs-'));
    try {
      const link = path.join(folder, 'link');
      symlinkSync(path.join(root, 'testdata/wire/attention_list.json'), link);
      expect(() => readFileSync(link)).toThrow(refused);
    } finally {
      rmSync(folder, { recursive: true });
    }
  });

  it('checks imports in the real Vite configuration', async () => {
    const { plugins } = await viteConfig({ command: 'build', mode: 'test' });
    expect(plugins.flat()).toContainEqual(expect.objectContaining({ name: 'outside-inputs' }));
  });

  it('refuses an unlisted import', () => {
    const { load } = outsideInputs();
    expect(() => load(path.join(root, 'docs/adr/index.json') + '?import')).toThrow(refused);
    expect(() => load(path.join(root, 'testdata/wire/attention_list.json'))).not.toThrow();
    expect(() => load(path.join(root, 'frontend/src/main.tsx'))).not.toThrow();
    expect(() => load('\0virtual:module')).not.toThrow();
  });
});
