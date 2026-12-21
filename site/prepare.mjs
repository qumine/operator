import { copyFile, mkdir } from 'node:fs/promises';
import { basename } from 'node:path';
import { assets } from './guides.mjs';

for (const source of assets) {
  const dir = source.startsWith('docs/') ? 'images' : 'downloads';
  await mkdir('public/' + dir, { recursive: true });
  await copyFile('../' + source, 'public/' + dir + '/' + basename(source));
}
