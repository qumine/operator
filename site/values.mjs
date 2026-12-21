import { parse } from 'yaml';

// Keep only guidance here. The chart supplies every key, type and default.
const groups = {
  'Image and registry': {
    'image.repository': 'Image path without a tag. Change this and `image.tag` together for a custom build.',
    'image.tag': 'Empty selects the chart appVersion. Set `"latest"` with `Always` for `ghcr.io/qumine/operator:latest` at startup. See [release selection](helm.md#choosing-a-release).',
    'image.pullPolicy': '`IfNotPresent`, `Always` or `Never`. Use `Always` for a moving tag.',
    imagePullSecrets: 'Existing Secrets in the release namespace, for example `[{name: ghcr-pull}]`. See [registry access](helm.md#registry-access).',
  },
  'Controller Pods': {
    replicaCount: 'One controller leads reconciliation. Multiple replicas also serve the management proxy.',
    extraArgs: 'Additional [controller flags](flags.md). Supply one argument per list entry.',
    'resources.requests.cpu': 'CPU requested for each controller Pod.',
    'resources.requests.memory': 'Memory requested for each controller Pod.',
    'resources.limits.memory': 'Memory ceiling per controller Pod. Game resources are configured separately.',
  },
  'Networking and downloads': {
    'gateway.enabled': 'Grant route access after [installing QuMine Gateway](helm.md#pair-with-qumine-gateway).',
    serverMetricsNamespace: 'Enable [private scrapes](helm.md#game-pod-metrics) from the selected namespace.',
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
    'Search for a key with site search or Find in page. Use nested keys in a values file or dotted paths with Helm. [Download values.yaml](/downloads/values.yaml)',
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
