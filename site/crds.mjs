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
  return 'Adapt the [worked example](../' + source + ') and verify prerequisites before applying.' + uid + '\n\n```yaml\n' +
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
    notes.push(label + ' — ' + (validation.message || '`' + validation.rule + '`'));
  }
  return notes.map(note => '- ' + note).join('\n');
}

// Deployment and deletion behavior depends on other objects and cannot be
// inferred from the schema defaults alone. Keep release schemas untouched.
const guidance = {
  MinecraftServer: 'Manage one Java or native Bedrock world. A resolvable [class and catalog](classes.md) are essential. Stopping keeps the PVC. [Deleting a server](uninstall.md) can remove it without a backup.',
  MinecraftBackup: 'Capture one world. Folia, Bedrock and Pumpkin need a stopped volume. See [scheduling and expiry](schedules.md).',
  MinecraftBackupLocation: '**Reserve a unique bucket or non-overlapping prefix per installation.** The [orphan sweep](backups.md#expiry-and-the-sweep) can delete another cluster’s archives.',
  MinecraftRestore: 'Replace a world on a new claim. [Protect your data](restore.md) before submitting. A successful switch normally deletes the original PVC.',
};

const serverFields = {
  'spec.backups.finalBackup': 'Request a final backup for initialized data on a class with backup storage. Namespace termination can bypass capture.',
  'status.storage.claimName': 'Active world PVC. It has no owner reference. The server finalizer can delete it even without a final backup on classes without storage.',
  'status.addresses[].port': 'Public game port. See [protocols and ports](../api/README.md#exposure-and-ports).',
  'status.bedrockAddresses[].port': 'Bedrock port for both TCP and UDP, normally 19132.',
};

function fields(parent, prefix, descriptions, depth = 0) {
  const result = [];
  for (const [key, field] of Object.entries(parent.properties ?? {})) {
    const path = prefix ? prefix + '.' + key : key;
    const envelope = !prefix && ['apiVersion', 'kind', 'metadata'].includes(key);
    const required = envelope ? 'manifest identity' : parent.required?.includes(key) ? 'required' : 'optional';
    const value = 'default' in field ? ' · default `' + JSON.stringify(field.default) + '`' : '';
    const item = field.items ?? field.additionalProperties;
    const title = depth < 2 && (field.properties || item?.properties)
      ? '#'.repeat(depth + 2) + ' ' + path : '**`' + path + '`**';
    result.push(title, '`' + type(field) + '` · ' + required + value,
      descriptions[path] ?? field.description?.replace(/\s+/g, ' ').replaceAll('<', '&lt;'), rules(field));
    if (item) {
      const constraints = rules(item);
      if (constraints) result.push('For each item', constraints);
      result.push(...fields(item, path + (field.items ? '[]' : '{}'), descriptions, depth + 1));
    } else if (field.properties) result.push(...fields(field, path, descriptions, depth + 1));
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
    'Supply apiVersion, kind and metadata with a name or generateName. Required fields apply when their parent exists. Defaults shown here come from the CRD. Controller behavior can supply additional defaults. `[]` marks list items and `{}` marks map values. Only the controller writes status. Check update rules on the resource and its parents for immutability and conditional changes.',
    rules(schema), ...fields(schema, '', kind === 'MinecraftServer' ? serverFields : {}),
  ].filter(Boolean).join('\n\n');
}
