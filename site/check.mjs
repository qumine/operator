// Check the generated HTML, including links from Starlight navigation and
// rewritten repository Markdown. External sites stay out of the build.
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { parse } from 'parse5';
import { site } from './url.mjs';

const anchors = new Map();
const links = [];
function inspect(node, page) {
  if (node.tagName === 'meta') {
    const attrs = Object.fromEntries(node.attrs.map(({ name, value }) => [name, value]));
    if (attrs.property === 'og:image' || attrs.name === 'twitter:image') {
      links.push([page, new URL(attrs.content).href]);
    }
  }
  for (const { name, value } of node.attrs ?? []) {
    if (name === 'id') anchors.get(page).add(value);
    if (name === 'href' || name === 'src') links.push([page, value]);
  }
  for (const child of node.childNodes ?? []) inspect(child, page);
}

for (const file of readdirSync('dist', { recursive: true })) {
  if (!file.endsWith('.html')) continue;
  // Astro emits the canonical /404/ route as GitHub Pages' 404.html.
  const route = file === '404.html' ? '404/' : file.replace(/index\.html$/, '');
  const page = new URL(route, site).href;
  anchors.set(page, new Set());
  inspect(parse(readFileSync('dist/' + file, 'utf8')), page);
}

// The repository and chart READMEs are also entry points to the published guides.
for (const file of ['README.md', 'charts/operator/README.md']) {
  const markdown = readFileSync('../' + file, 'utf8');
  for (const [href] of markdown.matchAll(/https:\/\/operator\.qumine\.io\/[^)"\s]*/g)) {
    links.push([new URL(file, site).href, href]);
  }
}

const missing = new Set();
for (const route of ['/', '/docs/']) {
  if (!anchors.has(new URL(route, site).href)) missing.add(route);
}
for (const [page, href] of links) {
  const url = new URL(href, page);
  if (url.origin !== site.origin) continue;
  const fragment = decodeURIComponent(url.hash.slice(1));
  url.hash = url.search = '';
  const file = decodeURIComponent(url.pathname.slice(site.pathname.length));
  const ids = anchors.get(url.href);
  if (!url.pathname.startsWith(site.pathname) || (ids ? fragment && !ids.has(fragment) : !file || !existsSync('dist/' + file))) {
    missing.add(page + ' → ' + href);
  }
}
if (missing.size) throw new Error('Broken local links\n' + [...missing].join('\n'));
console.log('Checked links and anchors in ' + anchors.size + ' pages.');
