import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { analytics } from './analytics.mjs';
import { sections } from './navigation.mjs';
import { site } from './url.mjs';

export default defineConfig({
  site: site.origin,
  trailingSlash: 'always',
  integrations: [
    starlight({
      title: 'QuMine Operator',
      favicon: '/images/operator-icon.png',
      social: [
        { icon: 'github', label: 'GitHub', href: 'https://github.com/qumine/operator' },
        { icon: 'discord', label: 'QuMine Discord', href: 'https://discord.gg/BaHJGws575' },
      ],
      components: {
        Header: './src/components/Header.astro',
        Footer: './src/components/Footer.astro',
        Hero: './src/components/Hero.astro',
        SiteTitle: './src/components/SiteTitle.astro',
      },
      expressiveCode: {
        defaultProps: { overridesByLang: { 'sh,bash,yaml': { wrap: true } } },
      },
      customCss: ['./src/styles/theme.css'],
      sidebar: sections,
      routeMiddleware: './src/sections.ts',
      head: [
        { tag: 'meta', attrs: { property: 'og:image', content: new URL('/images/logo.png', site).href } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: new URL('/images/logo.png', site).href } },
        { tag: 'meta', attrs: { property: 'og:image:alt', content: 'QuMine Operator redstone control console' } },
        { tag: 'meta', attrs: { name: 'twitter:card', content: 'summary' } },
        analytics,
      ],
    }),
  ],
});
