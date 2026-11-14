export interface Interface {
  name: string;
  type: string;
  operStatus: string;
  mac?: string;
  bridge?: string;
  speed?: number; // Mbit/s
  duplex?: string;
  stp?: string;
  vlans?: { vid: number; tagged: boolean }[];
  wifi?: { mode: string; ssid?: string; bssid?: string; peers?: unknown[] };
  addresses?: string[];
}

export interface Net {
  prefix: string;
  members: { node: string; port: string; address: string }[];
}

// Radio is a wifi link as one end sees it, signal in dBm and speeds in
// kbit/s.
export interface Radio {
  signal?: number;
  rxSpeed?: number;
  txSpeed?: number;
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

export interface LinkVlan {
  vid: number;
  a?: string;
  b?: string;
}

export interface Link {
  a: End;
  b: End;
  vlans?: LinkVlan[];
  mismatch?: boolean;
  wifi?: { kind: string; ssid?: string; a?: Radio; b?: Radio };
}

export interface Pos {
  x: number;
  y: number;
}

export interface Topology {
  nodes: Node[];
  links: Link[];
  nets: Net[];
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
// backup fetches the startup config of every device as one zip.
export async function backup() {
  const res = await fetch("/api/backup");
  if (!res.ok) {
    const msg = await res.json().then((j) => j.error, () => res.statusText);
    throw new Error(msg);
  }
  const name = /filename="([^"]+)"/.exec(res.headers.get("Content-Disposition") ?? "")?.[1] ?? "startup-config.zip";
  return {
    name,
    zip: await res.blob(),
    devices: Number(res.headers.get("X-Backup-Devices")),
    failed: Number(res.headers.get("X-Backup-Failed")),
  };
}

export const refresh = () => call<Topology>("POST", "/api/refresh");
export const removeDevice = (id: string) => call<Topology>("DELETE", `/api/devices/${encodeURIComponent(id)}`);
export const saveLayout = (pos: Record<string, Pos>) => call<void>("PUT", "/api/layout", pos);

export const addDevice = (d: { address: string; username?: string; password?: string; like?: string }) =>
  call<Topology>("POST", "/api/devices", d);

export interface VlanRequest {
  a: End;
  b: End;
  vid: number;
}

export interface DevicePlan {
  node: string;
  label: string;
  bridge?: string;
  untagged: string[];
  tagged: string[];
  changes: string[];
  warnings?: string[];
  error?: string;
}

export interface VlanPlan {
  vid: number;
  links: Link[];
  devices: DevicePlan[];
  ok: boolean;
}

export interface Outcome {
  node: string;
  label: string;
  status: "applied" | "unchanged" | "failed" | "skipped";
  error?: string;
  saved?: boolean;
  saveError?: string;
}

export interface VlanRoute {
  hops: { node: string; untagged: string[]; tagged: string[] }[];
  links: Link[];
}

export const routeVlan = (a: End, b: End) => call<VlanRoute>("POST", "/api/vlan/route", { a, b });
export const planVlan = (r: VlanRequest) => call<VlanPlan>("POST", "/api/vlan/plan", r);
export const applyVlan = (r: VlanRequest, save: boolean) =>
  call<{ plan: VlanPlan; results: Outcome[] }>("POST", "/api/vlan/apply", { ...r, save });
