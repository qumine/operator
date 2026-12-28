import { site } from './url.mjs';

// Self-hosted Plausible counts page views and outbound link clicks. The script
// loads only on the live hostname, so development and previews send nothing.
// Injected scripts are async, so an unreachable analytics server blocks no page.
export const analytics = {
  tag: 'script',
  content: `if (location.hostname === '${site.hostname}') {
  const script = document.createElement('script');
  script.dataset.domain = '${site.hostname}';
  script.src = 'https://analytics.infinytum.co/js/script.outbound-links.js';
  document.head.append(script);
}`,
};
