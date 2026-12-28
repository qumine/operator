# QuMine Operator documentation

The [homepage](https://operator.qumine.io/) and [guides](https://operator.qumine.io/docs/) share an Astro and Starlight build. With Node.js 26, run these commands from the repository root.

```sh
cd site
npm ci --ignore-scripts
npm run build
npm run preview
```

Edit guides in [docs](../docs/quickstart.md) or [api](../api/README.md). Register new pages in [guides.mjs](guides.mjs) and the [section navigation](navigation.mjs). The build copies downloads, renders Markdown, generates the search index and checks local links. The `Docs` check in [Pull Request](../.github/workflows/pull-request.yml) builds the site, and [Dev Release](../.github/workflows/dev-release.yml) deploys from public main only.

Helm keys, types and defaults come from the [chart](../charts/operator/values.yaml). Update [the value descriptions](values.mjs) when adding or removing keys. The build rejects missing or duplicate entries. Keep publishing procedures in `docs/maintainers/`.

The `css-what` override in [package.json](package.json) avoids security advisories in 8.0.0 and older. Remove it once `svgo` accepts a fixed version.

## Reference generation

The [CRD generator](crds.mjs) reads the storage version of each schema in the [chart](../charts/operator/crds/). Register each kind and its first complete example in [resources.mjs](resources.mjs). The example can be a YAML block or a shell heredoc. Keep controller-specific cautions alongside the generator. Edit schemas through their owning declarations and regenerate them following the [contributor guide](../CONTRIBUTING.md).

The build compares [flag table](../docs/flags.md) entries with flag registrations in the [controller](../cmd/operator/). Put each flag in the first column, wrapped in backticks, and document binary defaults separately from Helm settings. When moving a section, keep an anchor and link at the original URL. Empty Unreleased sections keep their anchor on Pages.

## Analytics

[analytics.mjs](analytics.mjs) adds our self-hosted [Plausible](https://plausible.io/data-policy) to every page. It counts page views and outbound link clicks without cookies. The script loads only on `operator.qumine.io`, so local builds send nothing.

## Artwork

The clock tower overlooks two server racks connected by redstone to the Operator console. Use the [daylight scene](src/assets/control-room.webp) for the light theme and the [dusk scene](src/assets/control-room-dusk.webp) for the dark theme. Both are transparent 1800 × 1200 WebP renders with identical framing.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="src/assets/control-room-dusk.webp">
  <img src="src/assets/control-room.webp" width="720" alt="A redstone control console connects two server racks beneath a clock tower on a floating island.">
</picture>

The [README logo](../docs/assets/logo.png) and [wordmark](../docs/assets/wordmark.svg) are separate so the text can follow the reader’s theme. Use the [compact icon](../docs/assets/operator-icon.png) for the site header and favicon. Its flatter camera angle keeps the command prompt visible at small sizes.

## Credits

The scenes were rendered in Blender Cycles with the server racks from [QuMine Server](https://github.com/qumine/server). Block materials use [Vanilla Normals Renewed by Poudingue](https://github.com/Poudingue/Vanilla-Normals-Renewed) and the [CC0 16×16 Block Texture Set by ARoachIFoundOnMyPillow](https://opengameart.org/content/16x16-block-texture-set). The wordmark uses [Outfit](https://github.com/Outfitio/Outfit-Fonts) converted to outlines.
