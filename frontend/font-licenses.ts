import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';
import type { Plugin } from 'vite';

export const FONT_PACKAGES = ['inter', 'jetbrains-mono'] as const;

const require = createRequire(import.meta.url);

/** The Open Font License requires its text to travel with the font files. */
export function fontLicenses(): Plugin {
  return {
    name: 'fishhawk:font-licenses',
    apply: 'build',
    generateBundle() {
      for (const name of FONT_PACKAGES) {
        const manifest = require.resolve(`@fontsource-variable/${name}/package.json`);
        this.emitFile({
          type: 'asset',
          fileName: `assets/${name}-OFL.txt`,
          source: readFileSync(path.join(path.dirname(manifest), 'LICENSE'), 'utf8'),
        });
      }
    },
  };
}
