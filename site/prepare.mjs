import { cp } from 'node:fs/promises';
import { assets } from './guides.mjs';

for (const [source, target] of Object.entries(assets)) await cp('../' + source, 'public/' + target);
