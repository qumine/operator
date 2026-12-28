import { parse } from 'yaml';
import { readFileSync, readdirSync } from 'node:fs';
import { examples, resources } from './resources.mjs';

const directory = new URL('../charts/operator/crds/', import.meta.url);
export const schemas = Object.fromEntries(readdirSync(directory).filter(file => file.endsWith('.yaml')).map(file => {
  const { spec } = parse(readFileSync(new URL(file, directory), 'utf8'));
  const version = spec.versions.find(v => v.storage);
  return [spec.names.kind, { file, scope: spec.scope, api: spec.group + '/' + version.name, schema: version.schema.openAPIV3Schema }];
}));
if (Object.keys(schemas).sort().join() !== [...resources].sort().join()) {
  throw new Error('Update the CRD examples and navigation for the installed kinds');
}

// Reuse the first complete manifest for each kind, including shell heredocs.
function example(kind) {
  const source = examples[kind];
  const markdown = readFileSync(new URL('../' + source, import.meta.url), 'utf8');
  const manifest = markdown.split(/^(?:```|---|YAML)$/m)
    .filter(block => block.includes('apiVersion: qumine.io/'))
    .map(block => block.slice(block.indexOf('apiVersion: qumine.io/')).trim())
    .find(block => block.includes('\nkind: ' + kind + '\n'));
  if (!manifest) throw new Error('Missing example for ' + kind);
  const uid = manifest.includes('_uid:') ? ' Replace sample UIDs with live values.' : '';
  return 'This manifest comes from the [guide](../' + source + ') that lists its prerequisites.' + uid + '\n\n```yaml\n' +
    manifest.replace(/\$\{server_uid:[^}]+\}/g, '11111111-2222-4333-8444-555555555555')
      .replace(/\$\{backup_uid:[^}]+\}/g, 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee') + '\n```';
}

function type(field) {
  if (field['x-kubernetes-int-or-string']) return 'integer or string';
  if (field.items) return 'array of ' + type(field.items);
  if (field.additionalProperties) return 'map of ' + type(field.additionalProperties);
  return field.type + (field.format ? ' (' + field.format + ')' : '');
}

function rules(field) {
  const notes = [];
  for (const key of ['minimum', 'maximum', 'minLength', 'maxLength', 'minItems', 'maxItems', 'maxProperties', 'pattern']) {
    if (key in field) notes.push(key + ' `' + field[key] + '`');
  }
  if (field.enum) notes.push('Allowed ' + field.enum.map(value => '`' + value + '`').join(', '));
  if (field['x-kubernetes-list-type']) notes.push('List type ' + field['x-kubernetes-list-type']);
  if (field['x-kubernetes-list-map-keys']) notes.push('Keys ' + field['x-kubernetes-list-map-keys'].join(', '));
  for (const validation of field['x-kubernetes-validations'] ?? []) {
    const label = validation.rule.includes('oldSelf') ? 'Update rule' : 'Validation';
    notes.push(label + ' — ' + (validation.message ? literals(validation.message) : '`' + validation.rule + '`'));
  }
  return notes.map(note => '- ' + note).join('\n');
}

// Deployment and deletion behavior depends on other objects and cannot be
// inferred from the schema defaults alone. Keep release schemas untouched.
const guidance = {
  MinecraftServer: 'One Java or Bedrock server with its own world. It needs a [class and catalog](classes.md). Stopping keeps the PVC. [Deleting a server](uninstall.md) can remove it without a backup.',
  MinecraftBackup: 'A backup of one world. Folia, Bedrock and Pumpkin need a stopped volume. See [scheduling and expiry](schedules.md).',
  MinecraftBackupLocation: '**Reserve a unique bucket or non-overlapping prefix per installation.** The [orphan sweep](backups.md#expiry-and-the-sweep) can delete another cluster\'s archives.',
  MinecraftRestore: 'Replaces a world on a new claim. A successful switch normally deletes the original PVC, so [protect your data](restore.md) first.',
};

// Kubernetes conditions and Gateway API references have long generic
// descriptions. Say only what applies to QuMine's own fields.
const shared = {
  'conditions[].lastTransitionTime': 'When the condition\'s status last changed.',
  'conditions[].message': 'Details for people. May be empty.',
  'conditions[].observedGeneration': 'The metadata.generation this condition was set for. A lower number than the current one means it is out of date.',
  'conditions[].reason': 'CamelCase identifier for the last change.',
  'arentRef.group': 'API group of the Gateway. Must be gateway.networking.k8s.io.',
  'arentRef.kind': 'Must be Gateway.',
  'arentRef.name': 'Name of the Gateway.',
  'arentRef.namespace': 'Namespace of the Gateway.',
  'arentRef.port': 'Select the listener with sectionName instead.',
  'arentRef.sectionName': 'Name of the listener. It must allow routes from the server\'s namespace.',
  'gateway.proxyProtocol': 'V2 sends players\' real addresses, for bans and rate limits, to Paper, Purpur, Leaf and Folia from 1.18 and Pumpkin from 26.4. Other versions and software receive plain TCP.',
};
// The class validates its Gateway references more strictly than the shared type.
const presence = { 'arentRef.namespace': 'required', 'arentRef.sectionName': 'required', 'arentRef.port': 'forbidden' };

const bySuffix = (map, path) => map[Object.keys(map).find(key => path.endsWith(key))];

// Keep wildcards, flags and placeholders that Markdown would change.
function literals(text) {
  return text.replace(/"([^"]*)"|(?:<[\w ]+>\/?)+/g,
    (match, quoted) => quoted === undefined || /^-|\*|--|</.test(quoted) ? '`' + (quoted ?? match) + '`' : match)
    .replace(/`[^`]*`|</g, match => match === '<' ? '&lt;' : match);
}

function describe(path, field) {
  const text = bySuffix(shared, path) ?? field.description;
  return text && literals(text.replace(/\s+/g, ' '));
}

function fields(parent, prefix, depth = 0) {
  const result = [];
  for (const [key, field] of Object.entries(parent.properties ?? {})) {
    const path = prefix ? prefix + '.' + key : key;
    const envelope = !prefix && ['apiVersion', 'kind', 'metadata'].includes(key);
    const required = envelope ? 'manifest identity' : bySuffix(presence, path) ?? (parent.required?.includes(key) ? 'required' : 'optional');
    const value = 'default' in field ? ' · default `' + JSON.stringify(field.default) + '`' : '';
    const item = field.items ?? field.additionalProperties;
    const title = depth < 2 && (field.properties || item?.properties)
      ? '#'.repeat(depth + 2) + ' ' + path : '**`' + path + '`**';
    result.push(title, '`' + type(field) + '` · ' + required + value,
      describe(path, field), rules(field));
    if (item) {
      const constraints = rules(item);
      if (constraints) result.push('For each item', constraints);
      result.push(...fields(item, path + (field.items ? '[]' : '{}'), depth + 1));
    } else if (field.properties) result.push(...fields(field, path, depth + 1));
  }
  return result;
}

export function resourceGuide(kind) {
  const { scope, api, schema, file } = schemas[kind];
  return [
    '`' + api + '` · ' + scope + ' · [API overview](../api/README.md) · [Source schema](https://github.com/qumine/operator/blob/main/charts/operator/crds/' + file + ')',
    guidance[kind] ?? schema.description?.replace(/\s+/g, ' '),
    '## Example', example(kind),
    '## Reading the schema',
    'A required field applies only when its parent exists. Defaults come from the CRD, and the controller can add others. `[]` marks list items and `{}` map values. Only the controller writes status. An update rule also applies to the fields below it.',
    rules(schema), ...fields(schema, ''),
  ].filter(Boolean).join('\n\n');
}
