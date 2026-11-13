export interface Interface {
  name: string;
  type: string;
  operStatus: string;
  mac?: string;
  bridge?: string;
}

export interface Info {
  hostname: string;
  vendor?: string;
  model?: string;
  serial?: string;
  chassisMac?: string;
  driver: string;
  modules: number;
  interfaces: Interface[];
}

export interface Node {
  id: string;
  label: string;
  managed: boolean;
  address?: string;
  error?: string;
  info?: Info;
}

export interface End {
  node: string;
  port?: string;
}

export interface Link {
  a: End;
  b: End;
}

export interface Pos {
  x: number;
  y: number;
}

export interface Topology {
  nodes: Node[];
  links: Link[];
  layout: Record<string, Pos>;
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? undefined : { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!res.ok) {
    const msg = await res.json().then((j) => j.error, () => res.statusText);
    throw new Error(msg);
  }
  return res.status === 204 ? (undefined as T) : res.json();
}

export const getTopology = () => call<Topology>("GET", "/api/topology");
export const refresh = () => call<Topology>("POST", "/api/refresh");
export const removeDevice = (id: string) => call<Topology>("DELETE", `/api/devices/${encodeURIComponent(id)}`);
export const saveLayout = (pos: Record<string, Pos>) => call<void>("PUT", "/api/layout", pos);

export const addDevice = (d: { address: string; username?: string; password?: string; like?: string }) =>
  call<Topology>("POST", "/api/devices", d);
