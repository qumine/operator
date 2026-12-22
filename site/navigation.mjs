import { resources } from './resources.mjs';
import { docSlug } from './url.mjs';

// The first page in each section is also the tab destination.
export const sections = [
  { label: 'Guides', items: ['quickstart', 'helm', 'classes', 'gateway', 'software', 'addons', 'import', 'bedrock', 'voice', 'bluemap', 'access'] },
  { label: 'Operations', items: ['lifecycle', 'backups', 'schedules', 'restore', 'recovery', 'proxy', 'stats', 'monitoring', 'troubleshooting', 'upgrades', 'uninstall'] },
  { label: 'Reference', items: ['reference', 'api', ...resources.map(kind => kind.toLowerCase()), 'updates', 'values', 'flags', 'manifests', 'controllers'] },
  { label: 'Project', items: ['changelog', 'releases', 'security', 'contributing', 'ci'] },
].map(({ label, items }) => ({ label, items: items.map(docSlug) }));
