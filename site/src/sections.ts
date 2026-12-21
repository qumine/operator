import { defineRouteMiddleware } from '@astrojs/starlight/route-data';

export const onRequest = defineRouteMiddleware(({ locals }) => {
  const route = locals.starlightRoute;
  const section = route.sidebar.find(group =>
    group.type === 'group' && group.entries.some(link => link.type === 'link' && link.isCurrent)
  );
  if (section?.type !== 'group') return;

  route.sidebar = [section];
  const links = section.entries.filter(entry => entry.type === 'link');
  const index = links.findIndex(link => link.isCurrent);
  route.pagination = { prev: links[index - 1], next: links[index + 1] };
});
