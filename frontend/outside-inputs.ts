import fs from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const frontend = fs.realpathSync(import.meta.dirname);
const repository = path.dirname(frontend);

const listed = fs
  .readFileSync(path.join(import.meta.dirname, 'outside-inputs.txt'), 'utf8')
  .split('\n')
  .filter((line) => line && !line.startsWith('#'))
  .map((glob) => {
    const parts = glob.split('*').map((part) => part.replace(/[.+?^${}()|[\]\\]/g, '\\$&'));
    return new RegExp(`^${parts.join('[^/]*')}$`);
  });

const inside = (folder: string, file: string) =>
  file === folder || file.startsWith(folder + path.sep);

/** Follows symbolic links. A file that doesn't exist keeps its name. */
function real(file: string): string {
  try {
    return fs.realpathSync(file);
  } catch {
    return file;
  }
}

/** Throws when `file` is in this repository, outside frontend/ and not in the list. */
export function checkOutsideInput(file: unknown): void {
  if (typeof file !== 'string' && !(file instanceof URL) && !Buffer.isBuffer(file)) return;
  const name =
    file instanceof URL || String(file).startsWith('file:')
      ? fileURLToPath(String(file))
      : String(file);
  // A symbolic link is an input itself, and so is the file behind it.
  const unlisted = [path.resolve(name), real(path.resolve(name))]
    .filter((target) => inside(repository, target) && !inside(frontend, target))
    .map((target) => path.relative(repository, target).split(path.sep).join('/'))
    .find((relative) => !listed.some((glob) => glob.test(relative)));
  if (unlisted === undefined) return;
  throw new Error(
    `The frontend checks read ${unlisted || 'the repository folder'}, but a change to it doesn't start them. ` +
      'Add it to frontend/outside-inputs.txt and to the ts filter in .github/workflows/ci.yml. ' +
      'For a folder, add a pattern for its files and read them by name.',
  );
}

/** Checks every file that a test reads with these functions. Vitest runs this before each test file. */
export function guardReads(): void {
  const guard = (module: object, names: string[]) => {
    const functions = module as Record<string, (...args: unknown[]) => unknown>;
    for (const name of names) {
      const original = functions[name]!;
      functions[name] = function (this: unknown, ...args: unknown[]) {
        checkOutsideInput(args[0]);
        return original.apply(this, args);
      };
    }
  };
  guard(fs, ['readFileSync', 'readFile', 'createReadStream', 'readdirSync', 'readdir']);
  guard(fs.promises, ['readFile', 'readdir']);
  // Named imports from node:fs see the new functions only after this.
  syncBuiltinESMExports();
}

/** Checks every file that Vite loads for an import, in tests and in the build. */
export function outsideInputs() {
  return {
    name: 'outside-inputs',
    enforce: 'pre' as const,
    load(id: string) {
      if (path.isAbsolute(id)) checkOutsideInput(id.replace(/[?#].*$/, ''));
    },
  };
}
