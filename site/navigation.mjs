import { docSlug } from './url.mjs';

// The first page in each section is also the tab destination.
export const sections = [
  { label: 'Guides', items: ['quickstart', 'helm', 'software', 'bedrock', 'access'] },
  { label: 'Operations', items: ['lifecycle', 'restore', 'stats', 'monitoring', 'troubleshooting', 'upgrades'] },
  { label: 'Reference', items: ['reference', 'values', 'api', 'controllers', 'backups', 'proxy', 'flags', 'manifests'] },
  { label: 'Project', items: ['changelog', 'releases', 'security', 'contributing', 'ci'] },
].map(({ label, items }) => ({ label, items: items.map(docSlug) }));
