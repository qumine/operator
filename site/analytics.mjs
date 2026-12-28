import { site } from './url.mjs';

// Self-hosted Plausible counts page views and outbound link clicks. The script
// loads only on the live hostname, so development and previews send nothing.
// Injected scripts are async, so an unreachable analytics server blocks no page.
// Until the script runs, plausible() queues events such as the one in 404.md.
export const analytics = {
  tag: 'script',
  content: `if (location.hostname === '${site.hostname}') {
  window.plausible = (...event) => (window.plausible.q ??= []).push(event);
  const script = document.createElement('script');
  script.dataset.domain = '${site.hostname}';
  script.src = 'https://analytics.infinytum.co/js/script.outbound-links.js';
  document.head.append(script);
}`,
};
