import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { docSlug, site } from './url.mjs';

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
        Hero: './src/components/Hero.astro',
        SiteTitle: './src/components/SiteTitle.astro',
      },
      expressiveCode: {
        defaultProps: { overridesByLang: { 'sh,bash,yaml': { wrap: true } } },
      },
      customCss: ['./src/styles/theme.css'],
      sidebar: [
        { label: 'Get started', items: ['quickstart', 'helm'] },
        { label: 'Manage worlds', items: ['lifecycle', 'access', 'backups'] },
        { label: 'Operations', items: ['stats', 'monitoring', 'troubleshooting'] },
        { label: 'Reference', items: ['reference', 'api', 'values', 'changelog'] },
        { label: 'Development', items: ['contracts', 'csi-test'] },
        { label: 'Project', items: ['contributing', 'ci', 'releases', 'security'] },
      ].map(({ label, items }) => ({ label, items: items.map(docSlug) })),
    }),
  ],
});
