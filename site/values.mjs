import { parse } from 'yaml';

// Keep only guidance here. The chart supplies every key, type and default.
const groups = {
  'Image and registry': {
    'image.repository': 'Image path without a tag. Change this and `image.tag` together for a custom build.',
    'image.tag': 'Empty selects the chart appVersion. See [release selection](helm.md#choosing-a-release).',
    'image.pullPolicy': '`IfNotPresent`, `Always` or `Never`. Use `Always` for a moving tag.',
    imagePullSecrets: 'Existing Secrets in the release namespace, for example `[{name: ghcr-pull}]`. See [registry access](helm.md#registry-access).',
  },
  'Controller Pods': {
    replicaCount: 'One replica leads reconciliation. All replicas serve the management proxy.',
    extraArgs: 'Additional [controller flags](flags.md). Supply one argument per list entry.',
    'resources.requests.cpu': 'CPU requested for each controller Pod.',
    'resources.requests.memory': 'Memory requested for each controller Pod.',
    'resources.limits.memory': 'Memory limit for each controller Pod. Each server sets its own game resources.',
  },
  'Networking and downloads': {
    'gateway.enabled': 'Grant route access after [installing QuMine Gateway](gateway.md).',
    serverMetricsNamespace: 'Enable [private scrapes](helm.md#game-pod-metrics) from the selected namespace.',
    downloadCacheService: 'QuMine Cache in service.namespace form, for classes that use it. See [download cache](helm.md#download-cache).',
    downloadProxy: 'Base URL for verified downloads. Leave empty to use upstream sources.',
    catalogMirrorService: 'Bundled runtime cache in service.namespace form. See [mirror configuration](helm.md#runtime-mirrors).',
    downloadMirrors: 'Map of runtime types to base URLs. An empty URL bypasses other mirrors for that type.',
  },
};

function collect(object, defaults, prefix = '') {
  for (const [key, value] of Object.entries(object)) {
    const name = prefix + key;
    if (value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).length) {
      collect(value, defaults, name + '.');
    } else {
      defaults.set(name, value);
    }
  }
}

export function valuesGuide(yaml) {
  const defaults = new Map();
  collect(parse(yaml), defaults);
  const lines = [
    'Use nested keys in a values file or dotted paths with `--set`. [Download values.yaml](/downloads/values.yaml)',
  ];
  for (const [heading, entries] of Object.entries(groups)) {
    lines.push('', '## ' + heading, '', '| Key and type | Default and usage |', '| --- | --- |');
    for (const [name, help] of Object.entries(entries)) {
      const value = defaults.get(name);
      if (!defaults.delete(name)) throw new Error('Stale or duplicate Helm value: ' + name);
      const type = Array.isArray(value) ? 'list' : Number.isInteger(value) ? 'integer' : typeof value;
      lines.push(`| \`${name}\` (${type}) | \`${JSON.stringify(value)}\` — ${help} |`);
    }
  }
  if (defaults.size) throw new Error('Undocumented Helm values: ' + [...defaults.keys()]);
  return lines.join('\n');
}
