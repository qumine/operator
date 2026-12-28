// Check the generated HTML, including links from Starlight navigation and
// rewritten repository Markdown. External sites stay out of the build.
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { parse } from 'parse5';
import { site, docSlug } from './url.mjs';
import { schemas } from './crds.mjs';
import { sections } from './navigation.mjs';

// Compare table entries (not incidental mentions) to every flag registration.
// controller-runtime registers --kubeconfig.
const flags = new Set(['kubeconfig']);
for (const file of readdirSync('../cmd/operator')) {
  if (!file.endsWith('.go') || file.endsWith('_test.go')) continue;
  const source = readFileSync('../cmd/operator/' + file, 'utf8');
  for (const [, name] of source.matchAll(/\bfs\.\w+\(\s*(?:&[^,]+,\s*)?"([\w-]+)"/g)) flags.add(name);
}
const rows = readFileSync('../docs/flags.md', 'utf8').split('\n').filter(line => line.startsWith('| `--'));
for (const row of rows) {
  for (const [, name] of row.split('|')[1].matchAll(/`--([\w-]+)`/g)) {
    if (!flags.delete(name)) throw new Error('Unknown or duplicate controller flag: ' + name);
  }
}
if (flags.size) throw new Error('Undocumented controller flags: ' + [...flags].join(', '));

const anchors = new Map();
const headings = new Map();
const links = [];
const code = new Map();
const text = (node) => node.value ?? (node.childNodes ?? []).map(text).join('');
function inspect(node, page) {
  if (node.tagName === 'h1') headings.get(page).push(text(node).trim());
  if (node.tagName === 'code' && node.childNodes.length === 1) {
    const value = node.childNodes[0].value;
    if (value) code.get(page).add(value);
  }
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
  headings.set(page, []);
  code.set(page, new Set());
  const html = readFileSync('dist/' + file, 'utf8');
  if (html.includes("plausible?.('404')") !== (file === '404.html')) {
    throw new Error('Expected the 404 event on the 404 page only: ' + page);
  }
  inspect(parse(html), page);
}

// Astro rejects a navigation entry without a page, but not the reverse.
const listed = sections.flatMap(({ items }) => items.map(item => new URL(item + '/', site).href));
for (const page of anchors.keys()) {
  if (page.startsWith(new URL('docs/', site).href) && !listed.includes(page)) {
    throw new Error('Page missing from the section navigation: ' + page);
  }
}

// A valid link check alone misses code that Markdown silently rewrites.
for (const [kind, { schema }] of Object.entries(schemas)) {
  const route = new URL(docSlug(kind.toLowerCase()) + '/', site).href;
  function checkPatterns(field) {
    if (field.pattern && !code.get(route)?.has(field.pattern)) {
      throw new Error('Missing or altered validation pattern in ' + route + ': ' + field.pattern);
    }
    for (const child of Object.values(field.properties ?? {})) checkPatterns(child);
    if (field.items) checkPatterns(field.items);
    if (field.additionalProperties) checkPatterns(field.additionalProperties);
  }
  checkPatterns(schema);
}

// The repository and chart READMEs are also entry points to the published guides.
for (const file of ['README.md', 'charts/operator/README.md']) {
  const markdown = readFileSync('../' + file, 'utf8');
  for (const [href] of markdown.matchAll(/https:\/\/operator\.qumine\.io\/[^)"\s]*/g)) {
    links.push([new URL(file, site).href, href]);
  }
}

for (const [page, titles] of headings) {
  if (titles.length !== 1 || !titles[0]) throw new Error('Expected one non-empty h1 on ' + page);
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
  const file = decodeURIComponent(url.pathname.slice(1));
  const ids = anchors.get(url.href);
  if (ids ? fragment && !ids.has(fragment) : !file || !existsSync('dist/' + file)) {
    missing.add(page + ' → ' + href);
  }
}
if (missing.size) throw new Error('Broken local links\n' + [...missing].join('\n'));
console.log('Checked links and anchors in ' + anchors.size + ' pages.');
