export interface Interface {
  name: string;
  type: string;
  operStatus: string;
  adminStatus?: string;
  // The link-down alarm of the port is shelved on the device.
  shelved?: boolean;
  mac?: string;
  bridge?: string;
  speed?: number; // Mbit/s
  duplex?: string;
  stp?: string;
  vlans?: { vid: number; tagged: boolean }[];
  // phy is the radio an access point is on, such as radio0.
  wifi?: { mode: string; ssid?: string; phy?: string; bssid?: string; peers?: unknown[] };
  addresses?: string[];
  configured?: string[];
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
  software?: { compatible: string; booted?: string; version?: string };
  config?: "saved" | "unsaved";
  alarms?: Alarm[];
  // Set for a device with the alarm model, where the alarm of a port
  // can be shelved.
  hasAlarms?: boolean;
  // The wifi radios. band is what a radio is set to, bands what it
  // can do.
  radios?: { name: string; band?: string; bands?: string[] }[];
}

export interface Alarm {
  severity: string;
  type: string;
  resource?: string;
  text?: string;
  since?: string;
}

export interface SaveResult {
  id: string;
  label: string;
  error?: string;
}

// saveConfig copies running to startup on the given devices and
// returns the topology as it is after.
export const saveConfig = (nodes: string[]) => call<{ results: SaveResult[]; topology: Topology }>("POST", "/api/save", { nodes });

export interface UpgradeDevice {
  id: string;
  label: string;
  canary?: boolean;
  state: "waiting" | "installing" | "installed" | "restarting" | "done" | "failed" | "skipped";
  percent?: number;
  message?: string;
  error?: string;
  from?: string;
  to?: string;
}

export interface Upgrade {
  state: "idle" | "canary" | "installing" | "restarting" | "done" | "failed" | "cancelled";
  type?: string;
  file?: string;
  version?: string;
  error?: string;
  devices: UpgradeDevice[];
}

export interface Node {
  id: string;
  label: string;
  managed: boolean;
  address?: string;
  // Every address an unmanaged neighbor may answer on, the first being
  // the one it advertises.
  addresses?: string[];
  error?: string;
  info?: Info;
  // How a node that does not speak LLDP is known: as a client of an
  // access point, or from the MAC table of a bridge. mac is then all
  // that is known of it for certain.
  found?: "wifi" | "mac";
  mac?: string;
}

export interface End {
  node: string;
  port?: string;
}

export interface LinkVlan {
  vid: number;
  a?: string;
  b?: string;
  mismatch?: boolean;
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
  // The devices that tell about changes as they happen.
  followed: string[];
  // The devices that need a login, since they have none or refused
  // the one they have.
  locked: string[];
  // name is empty for a project that is not kept in a file. sealed is
  // one whose password has not been given since Koll was started.
  // choose is set when no project is open yet and one is to be picked.
  project: { name: string; protected: boolean; sealed: boolean; choose?: boolean };
  version?: string;
  // The neighbors that are not managed and that a login can be tried
  // on. via is the managed device each is next to, and the port there.
  neighbors?: Neighbor[];
}

export interface Neighbor {
  id: string;
  label: string;
  address: string;
  via: string;
}

// tryNeighbors tries the login of the device next to each neighbor on
// it, and adds those that take it. With deep it goes on to what is
// found behind them.
export const tryNeighbors = (nodes: string[], deep: boolean) =>
  call<{ added: number; topology: Topology }>("POST", "/api/neighbors", { nodes, deep });

// The key the server wants with every request. Koll gives it in the
// address it is opened with, after the #. It is kept in the browser,
// for this address only, so that the page can be opened again without
// it, and taken out of the address bar.
let key = localStorage.getItem("koll-key") ?? "";
function keyFromAddress() {
  const given = /(?:^#|&)key=([0-9a-f]+)/.exec(location.hash);
  if (!given) return false;
  setKey(given[1]);
  history.replaceState(null, "", location.pathname + location.search);
  return true;
}
keyFromAddress();
// The address with the key, given to a page that is already open.
addEventListener("hashchange", () => {
  if (keyFromAddress()) location.reload();
});
export function setKey(k: string) {
  key = k;
  localStorage.setItem("koll-key", k);
}
const keyed = (headers: Record<string, string> = {}) => (key ? { ...headers, "X-Koll-Key": key } : headers);
// withKey puts the key in an address, for a stream of events and a
// WebSocket, which cannot be given a header.
export const withKey = (url: string) => (key ? `${url}${url.includes("?") ? "&" : "?"}key=${key}` : url);

// locked is called when the server refuses the key, or wants one that
// the page does not have.
let locked = () => {};
export function whenLocked(fn: () => void) {
  locked = fn;
}

async function refused(res: Response) {
  if (res.ok) return;
  if (res.status === 401) locked();
  const msg = await res.json().then((j) => j.error, () => res.statusText);
  throw new Error(msg);
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: keyed(body === undefined ? {} : { "Content-Type": "application/json" }),
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  await refused(res);
  return res.status === 204 ? (undefined as T) : res.json();
}

export const getTopology = () => call<Topology>("GET", "/api/topology");
export interface NetworkRequest {
  vid: number;
  prefix: string;
  nodes: string[];
}

export interface L3Plan {
  node: string;
  label: string;
  bridge?: string;
  interface?: string;
  address?: string;
  changes: string[];
  error?: string;
}

export interface NetworkPlan {
  prefix: string;
  devices: L3Plan[];
  ok: boolean;
}

export interface NetworkResult {
  node: string;
  label: string;
  status: "applied" | "unchanged" | "failed" | "skipped";
  error?: string;
  saved?: boolean;
  saveError?: string;
}

export const planNetwork = (r: NetworkRequest) => call<NetworkPlan>("POST", "/api/network/plan", r);
export const applyNetwork = (r: NetworkRequest, save: boolean) =>
  call<{ plan: NetworkPlan; results: NetworkResult[] }>("POST", "/api/network/apply", { ...r, save });

// WifiRequest asks for an SSID on the radios of nodes that are on one
// of bands. vids is another VLAN than vid, for the devices that have
// one.
export interface WifiRequest {
  ssid: string;
  nodes: string[];
  bands: string[];
  // The interface to make for a band, by band.
  names?: Record<string, string>;
  passphrase?: string;
  security?: string;
  roaming: boolean;
  steering: boolean;
  vid?: number;
  vids?: Record<string, number>;
  uplink?: End;
  // The uplink port carries the VLAN tagged, and is not an access port.
  uplinkTagged?: boolean;
  // Also on the links that are another way to the uplink.
  redundant?: boolean;
}

export interface WifiDevicePlan {
  node: string;
  label: string;
  // Set for a device that sends the SSID. The others carry its VLAN.
  ap: boolean;
  interfaces?: { name: string; radio: string; band: string; new?: boolean }[];
  vid?: number;
  changes: string[];
  warnings?: string[];
  error?: string;
  dangerous?: boolean;
}

export interface WifiPlan {
  ssid: string;
  devices: WifiDevicePlan[];
  links?: Link[];
  warnings?: string[];
  ok: boolean;
  dangerous?: boolean;
}

export const planWifi = (r: WifiRequest) => call<WifiPlan>("POST", "/api/wifi/plan", r);
export const applyWifi = (r: WifiRequest, save: boolean, confirm: boolean) =>
  call<{ plan: WifiPlan; results: NetworkResult[] }>("POST", "/api/wifi/apply", { ...r, save, confirm });

export interface AddressRequest {
  node: string;
  port: string;
  address: string;
  remove: boolean;
}

export interface AddressPlan {
  label: string;
  changes: string[];
  warnings?: string[];
  error?: string;
  dangerous?: boolean;
}

export const planAddress = (r: AddressRequest) => call<AddressPlan>("POST", "/api/address/plan", r);
export const applyAddress = (r: AddressRequest, save: boolean, confirm: boolean) =>
  call<{ plan: AddressPlan; applied: boolean; saved?: boolean; saveError?: string }>("POST", "/api/address/apply", { ...r, save, confirm });

export interface PortList {
  id: string;
  label: string;
  ports: string[];
}

export interface PortResult {
  id: string;
  label: string;
  disabled: string[];
  skipped?: string[];
  error?: string;
  saved?: boolean;
  saveError?: string;
}

// unusedPorts reads all devices again and lists their ports that are
// switched on but have no link.
export const unusedPorts = () => call<{ devices: PortList[] }>("POST", "/api/ports/unused", {});
// shelvePorts puts the link-down alarms of ports on one device aside,
// or takes them back, and returns the topology as it is after.
export const shelvePorts = (node: string, ports: string[], shelve: boolean) =>
  call<Topology>("POST", "/api/ports/shelve", { node, ports, shelve });
export const disablePorts = (ports: Record<string, string[]>, save: boolean) =>
  call<{ results: PortResult[] }>("POST", "/api/ports/disable", { ports, save });


export const getUpgrade = () => call<Upgrade>("GET", "/api/upgrade");

// cancelUpgrade stops the upgrade, which it can until the devices are
// restarted.
export const cancelUpgrade = () => call<Upgrade>("POST", "/api/upgrade/cancel");

// startUpgrade uploads the file and starts the upgrade. The form has
// the fields type, canary and file.
export async function startUpgrade(form: FormData): Promise<Upgrade> {
  const res = await fetch("/api/upgrade", { method: "POST", body: form, headers: keyed() });
  await refused(res);
  return res.json();
}

export interface RestoreResult {
  id: string;
  label: string;
  file?: string;
  status: "differs" | "same" | "missing" | "restored" | "failed";
  error?: string;
}

// restore sends a backup zip. Without nodes it only compares the backup
// with what the devices have in the datastore named by to. With nodes,
// those devices get their file written there, the furthest away first.
export async function restore(zip: File, to: "startup" | "running", nodes?: string[]): Promise<{ results: RestoreResult[]; topology?: Topology }> {
  const form = new FormData();
  form.append("file", zip);
  form.append("to", to);
  if (nodes) form.append("apply", "1");
  for (const n of nodes ?? []) form.append("nodes", n);
  const res = await fetch("/api/restore", { method: "POST", body: form, headers: keyed() });
  await refused(res);
  return res.json();
}

// backup fetches the startup config of every device as one zip.
export async function backup() {
  const res = await fetch("/api/backup", { headers: keyed() });
  await refused(res);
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

// login tries a user and password on every device that needs a login.
// Those that refuse are still in locked in the answer.
export const login = (username: string, password: string) => call<Topology>("POST", "/api/login", { username, password });

export interface ProjectFile {
  name: string;
  protected: boolean;
  devices: number;
}

// listProjects is the projects there are to open at the start.
export const listProjects = () => call<{ projects: ProjectFile[] }>("GET", "/api/projects");

// openProject opens one of them, or with create makes a new one.
export const openProject = (name: string, create = false) => call<Topology>("POST", "/api/project/open", { name, create });

// unlockProject gives the project password, which opens the logins in
// the project file.
export const unlockProject = (password: string) => call<Topology>("POST", "/api/project/unlock", { password });

// setProjectPassword gives the project a password or another one. An
// empty one takes it away, and the logins out of the file.
export const setProjectPassword = (password: string) => call<Topology>("POST", "/api/project/password", { password });

export const addDevice = (d: { address: string; username?: string; password?: string; like?: string }) =>
  call<Topology>("POST", "/api/devices", d);

export interface VlanRequest {
  a: End;
  b: End;
  vid: number;
  // Only the shortest path, without the redundant links.
  shortest?: boolean;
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
  warnings?: string[];
  // Set when applying cuts the tool off from a switch. It then has to
  // be confirmed.
  dangerous?: boolean;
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
  warnings?: string[];
}

export const routeVlan = (a: End, b: End, shortest: boolean) => call<VlanRoute>("POST", "/api/vlan/route", { a, b, shortest });
export const planVlan = (r: VlanRequest) => call<VlanPlan>("POST", "/api/vlan/plan", r);
export const applyVlan = (r: VlanRequest, save: boolean, confirm: boolean) =>
  call<{ plan: VlanPlan; results: Outcome[] }>("POST", "/api/vlan/apply", { ...r, save, confirm });
