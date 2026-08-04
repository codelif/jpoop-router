const loaders = {
  clients: () => import('./views/Clients.svelte'),
  uplink: () => import('./views/Uplink.svelte'),
  credentials: () => import('./views/Credentials.svelte'),
  usage: () => import('./views/Usage.svelte'),
  events: () => import('./views/Events.svelte'),
  control: () => import('./views/Control.svelte'),
  maintenance: () => import('./views/Maintenance.svelte'),
  account: () => import('./views/Account.svelte'),
};

export async function loadAdminView(view) {
  return (await loaders[view]()).default;
}
