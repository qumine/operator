// Keep the Markdown readable on GitHub. Only these sources ship to Pages.
import { readFile } from 'node:fs/promises';
import { posix as path } from 'node:path';
import { resources } from './resources.mjs';
import { schemas, resourceGuide } from './crds.mjs';
import { valuesGuide } from './values.mjs';
import { docSlug } from './url.mjs';

const repo = 'https://github.com/qumine/operator';
const pages = {
  'docs/classes.md': ['classes', 'Classes and catalogs', 'Choose a class, catalog, default and exposure for each world.'],
  'docs/gateway.md': ['gateway', 'Gateway and wake-on-join', 'Publish a Java hostname and test idle sleep and wake.'],
  'docs/addons.md': ['addons', 'Addons and modpacks', 'Install verified plugins, mods and Modrinth packs.'],
  'docs/import.md': ['import', 'Import a world', 'Initialize a new world from an archive or a completed backup.'],
  'docs/bluemap.md': ['bluemap', 'BlueMap', 'Show a live 3D map of a Java world with the BlueMap plugin or mod.'],
  'docs/voice.md': ['voice', 'Voice chat', 'Share a public Simple Voice Chat port across Java worlds.'],
  'docs/schedules.md': ['schedules', 'Schedules and retention', 'Schedule backups in UTC and protect updates and deletion.'],
  'docs/recovery.md': ['recovery', 'Versioned recovery', 'Restore a saved runtime selection and compatible data.'],
  'docs/uninstall.md': ['uninstall', 'Uninstall and cleanup', 'Preserve data while retiring worlds and removing the operator.'],
  'docs/updates.md': ['updates', 'Updates and ports', 'Check when server changes apply and how ports are published.'],
  ...Object.fromEntries(resources.map(kind => ['charts/operator/crds/' + schemas[kind].file,
    [kind.toLowerCase(), kind, 'Fields, defaults, validation and update rules for ' + kind + '.']])),

  'docs/quickstart.md': ['quickstart', 'Your first server', 'Create a Paper world and join through a local port forward.'],
  'docs/helm.md': ['helm', 'Helm installation', 'Choose a runtime catalog, connect a Gateway or expose a Service directly.'],
  'docs/software.md': ['software', 'Versions and server packs', 'Select a runtime, verify a server ZIP and check software upgrades before switching.'],
  'docs/bedrock.md': ['bedrock', 'Bedrock and cross-play', 'Choose a native Bedrock world or run Geyser alongside Java.'],
  'docs/access.md': ['access', 'Player access', 'Manage operators, allowlists and in-game access changes.'],
  'docs/lifecycle.md': ['lifecycle', 'Server lifecycle', 'Stop a server safely, diagnose volume holds and recover a previous version.'],
  'docs/restore.md': ['restore', 'Back up and restore', 'Create a MinecraftBackup and restore a verified backup to a new volume.'],
  'docs/stats.md': ['stats', 'Live server stats', 'Read player counts, tick times, memory use and installation progress.'],
  'docs/monitoring.md': ['monitoring', 'Logs and metrics', 'Collect controller logs and scrape game metrics with Prometheus or VictoriaMetrics.'],
  'docs/troubleshooting.md': ['troubleshooting', 'Troubleshooting', 'Find why a server is waiting or a player cannot join.'],
  'docs/upgrades.md': ['upgrades', 'Operator upgrades', 'Update CRDs and the controller while preserving access to existing worlds.'],
  'docs/reference.md': ['reference', 'Operator reference', 'Find server resources, runtime settings, controller flags and operational limits.'],
  'charts/operator/values.yaml': ['values', 'Helm values', 'Look up every Operator chart setting, its type and its default.'],
  'api/README.md': ['api', 'Kubernetes API', 'Check server fields, update rules and status ownership.'],
  'docs/controllers.md': ['controllers', 'Controller architecture', 'Understand controller identity, reconciliation and the objects created for each world.'],
  'docs/backups.md': ['backups', 'Backup storage', 'Configure archive retention, upload verification and terrain resets.'],
  'docs/proxy.md': ['proxy', 'Console, files and proxy', 'Check access to HTTP services, files, stats and the console.'],
  'docs/flags.md': ['flags', 'Controller flags', 'Configure operator ports, network policy and runtime downloads.'],
  'docs/manifests.md': ['manifests', 'Kubernetes manifests', 'Install the CRDs and controller without Helm.'],
  'CHANGELOG.md': ['changelog', 'Changelog', 'Review Operator releases and migration steps.'],
  'docs/releases.md': ['releases', 'Verify a release', 'Check the provenance of release files, images and charts.'],
  'SECURITY.md': ['security', 'Report a security issue', 'Report security concerns privately.'],
  'CONTRIBUTING.md': ['contributing', 'Contributing', 'Build and test QuMine Operator and prepare a signed-off contribution.'],
  'docs/ci.md': ['ci', 'Pull request checks', 'Understand the CI and merge queue checks.'],
};

export const assets = [
  'charts/operator/values.yaml',
  'docs/assets/logo.png',
  'docs/assets/operator-icon.png',
];

function link(source, href) {
  if (/^(?:https?:|mailto:|#|\/)/.test(href)) return href;
  const [file, fragment] = href.split('#');
  const name = path.normalize(path.join(path.dirname(source), file));
  const hash = fragment ? '#' + fragment : '';
  if (pages[name]) return '/' + docSlug(pages[name][0]) + '/' + hash;
  if (assets.includes(name)) {
    return (name.startsWith('docs/') ? '/images/' : '/downloads/') + path.basename(name);
  }
  return repo + '/blob/main/' + name + hash;
}

// Keep links relative on GitHub and resolve them for Pages only at render time.
export async function loadGuides({ config, parseData, renderMarkdown, store }) {
  for (const [source, [slug, label, description]] of Object.entries(pages)) {
    const filePath = '../' + source;
    const fileURL = new URL(filePath, config.root);
    const id = docSlug(slug);
    const generated = resources.includes(label);
    const text = generated ? resourceGuide(label) : await readFile(fileURL, 'utf8');
    const title = generated || slug === 'values' ? label : text.match(/^# (.+)/)?.[1];
    if (!title) throw new Error('Missing top-level heading in ' + source);
    // Generated help uses the same relative links as the Markdown guides.
    const linkBase = generated || slug === 'values' ? 'docs/generated.md' : source;
    const body = (slug === 'values' ? valuesGuide(text) : text.replace(/^# [^\n]+\n/, ''))
      .replace(/^## Unreleased\s*(?=^## )/m, '<a id="unreleased"></a>\n\n')
      // Schema regexes can contain ](. Preserve code spans and fenced examples.
      .replace(/```[\s\S]*?```|`[^`\n]*`|\]\(([^)\s]+)\)/g,
        (match, href) => href ? '](' + link(linkBase, href) + ')' : match)
      .replace(/^```promql$/gm, '```text'); // Expressive Code has no PromQL grammar.
    const data = await parseData({
      id,
      filePath,
      data: { title, description, editUrl: generated ? false : repo + '/edit/main/' + source, sidebar: { label } },
    });
    const rendered = await renderMarkdown(body, { fileURL });
    store.set({ id, body, data, rendered, filePath });
  }
}
