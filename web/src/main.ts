import cytoscape from "cytoscape";
import fcose from "cytoscape-fcose";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import "@fontsource-variable/geist/wght.css";
import "@fontsource-variable/geist-mono/wght.css";
import jack from "./jack.png";
import * as api from "./api";

const $ = <T extends HTMLElement>(sel: string) => document.querySelector<T>(sel)!;
const css = (name: string) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();

// The page is light or dark as the system is, until the user says
// otherwise with the button in the top bar. That is remembered.
let theme = "";
try {
  theme = localStorage.getItem("theme") ?? "";
} catch {
  // No storage, then it follows the system.
}
if (theme) document.documentElement.dataset.theme = theme;

let topo: api.Topology = { nodes: [], links: [], nets: [], layout: {}, followed: [], locked: [], project: { name: "", protected: false, sealed: false } };
let selectedNet: string | null = null;

// Alarms come worst first from the server.
const alarmNodes = () => topo.nodes.filter((n) => n.info?.alarms?.length);

function alarmClass(n: api.Node) {
  const worst = n.info?.alarms?.[0];
  if (!worst) return "";
  return ["critical", "major", "minor", "warning"].includes(worst.severity) ? `alarm-${worst.severity}` : "alarm-indeterminate";
}

// The map follows the network by itself. The server holds a stream open
// to every device and is told when something on one changes. This page
// holds a stream open to the server, and reads the topology again when
// the server says that it is no longer what the page has.
//
// The map is drawn again at once, with one exception: redrawing lets go
// of a device that is being dragged, so that waits until it is dropped.
//
// The side panel is another matter. Drawing it again takes the cursor
// out of a field the user is typing in and closes a menu that is open.
// So the panel alone waits while the user types, and is drawn when they
// are done. Only typing counts. A box that was ticked or a field that
// was clicked in keeps the focus long after, and must not hold anything
// back.
let seen = -1; // the number of the state the page shows
let stale = false; // the server has something newer
let working = 0; // requests of the user's own that are under way
let holdPanel = false; // the panel is not to be drawn right now
let panelStale = false; // and has something new to show when it may
let live: EventSource | null = null;

function typing() {
  const e = document.activeElement;
  if (!e?.closest("#panel")) return false;
  return e.matches("textarea, select, input:not([type=checkbox]):not([type=radio]):not([type=file]):not([type=button]):not([type=submit])");
}

async function catchUp() {
  if (panelStale && !typing()) {
    panelStale = false;
    renderPanel();
  }
  if (!stale || document.hidden || working > 0 || cy.nodes(":grabbed").nonempty()) return;
  stale = false;
  let t;
  try {
    t = await api.getTopology();
  } catch {
    stale = true; // the server is away, the next round may do better
    return;
  }
  holdPanel = typing();
  try {
    render(t);
  } finally {
    holdPanel = false;
  }
}
// What had to wait is shown once the user is done.
setInterval(catchUp, 500);

// A page that nobody looks at does not listen. The server takes an open
// stream as someone watching, and leaves the devices more alone when
// nobody is.
function listen() {
  if (document.hidden) {
    live?.close();
    live = null;
    return;
  }
  if (live) return;
  live = new EventSource(api.withKey("/api/events"));
  live.onmessage = (m) => {
    const seq = JSON.parse(m.data).seq as number;
    // The first number is of the state the page has just read. After
    // that, another number is news.
    if (seen !== -1 && seq !== seen) stale = true;
    seen = seq;
    catchUp();
  };
  // The browser opens a broken stream again by itself. The server may
  // have been started again in between, and its numbers with it, so
  // what it then has counts as news whatever the number.
  live.onerror = () => {
    if (seen !== -1) seen = -2;
  };
}
document.addEventListener("visibilitychange", () => {
  // Things may have happened while the page was not listening.
  if (!document.hidden && seen !== -1) stale = true;
  listen();
  catchUp();
});

// netLabel is the lines under a device name on the map: its IPv4
// addresses with prefix length, cut short when there are many.
function netLabel(id: string) {
  const mine = topo.nets
    .filter((n) => !n.prefix.includes(":"))
    .flatMap((n) => n.members.filter((m) => m.node === id).map((m) => `${m.address}/${n.prefix.split("/")[1]}`));
  return mine.length > 3 ? [...mine.slice(0, 2), `+${mine.length - 2} more`] : mine;
}

function markNet() {
  cy.nodes().removeClass("net");
  const net = topo.nets.find((n) => n.prefix === selectedNet);
  for (const m of net?.members ?? []) cy.getElementById(m.node).addClass("net");
}
let selected: string | null = null;
let selectedLink: string | null = null;

// linkKey names a link by its ends, since the order of links can change
// between reads.
const linkKey = (l: api.Link) => `${l.a.node}/${l.a.port ?? ""}|${l.b.node}/${l.b.port ?? ""}`;

// ranges writes VLAN IDs short, 10,20-22.
function ranges(vids: number[]) {
  const out: string[] = [];
  for (let i = 0; i < vids.length; i++) {
    let j = i;
    while (j + 1 < vids.length && vids[j + 1] === vids[j] + 1) j++;
    out.push(j > i ? `${vids[i]}-${vids[j]}` : `${vids[i]}`);
    i = j;
  }
  return out.join(",");
}

// wifiText is the map label of a radio link: the network name and the
// weaker of the two signals, which is what limits the link.
function wifiText(l: api.Link) {
  if (!l.wifi) return "";
  const sig = [l.wifi.a?.signal, l.wifi.b?.signal].filter((s): s is number => !!s);
  return ["wifi", l.wifi.ssid, sig.length ? `${Math.min(...sig)} dBm` : ""].filter(Boolean).join(" ");
}

// passing is the VLANs a link carries: the ones that are not marked as
// a mismatch. With only one end known that is all that end has.
function passing(l: api.Link) {
  return (l.vlans ?? []).filter((v) => !v.mismatch).map((v) => v.vid);
}

// vlan is the VLAN being set up, or null outside VLAN mode. The user
// picks a port on each end switch. The switches between are worked out
// by the server.
interface VlanDraft {
  a?: api.End;
  b?: api.End;
  vid: string;
  save: boolean;
  // The user has said yes to a plan that cuts the tool off from a
  // switch.
  confirm?: boolean;
  // Only the shortest path. Normally every link that traffic between
  // the ends could take gets the VLAN.
  shortest: boolean;
  route?: api.VlanRoute;
  plan?: api.VlanPlan;
  results?: api.Outcome[];
  error?: string;
  busy?: boolean;
}
let vlan: VlanDraft | null = null;

cytoscape.use(fcose);

// labelWidth is how wide the text in the middle of a link may be before
// it wraps.
const labelWidth = 100;

const cy = cytoscape({
  container: $("#map"),
  minZoom: 0.1,
  maxZoom: 2.5,
});

// fitView shows the whole network, without blowing a small one up.
// The view then follows the size of the map area until the user pans
// or zooms, which makes it theirs to keep.
let autoView = false;
function fitView() {
  cy.resize();
  const pad = 60, room = 0;
  const bb = cy.elements().boundingBox();
  const w = cy.width() - room - 2 * pad, h = cy.height() - 2 * pad;
  if (bb.w > 0 && bb.h > 0 && w > 0 && h > 0) {
    const zoom = Math.max(cy.minZoom(), Math.min(w / bb.w, h / bb.h, 1));
    cy.viewport({ zoom, pan: { x: pad + (w - zoom * bb.w) / 2 - zoom * bb.x1, y: pad + (h - zoom * bb.h) / 2 - zoom * bb.y1 } });
  } else {
    cy.fit(undefined, pad);
    if (cy.zoom() > 1) cy.zoom({ level: 1, renderedPosition: { x: cy.width() / 2, y: cy.height() / 2 } });
  }
  autoView = true;
}
cy.on("scrollzoom pinchzoom dragpan", () => (autoView = false));
new ResizeObserver(() => {
  // Nothing to fit while another view is shown.
  if ($("#map").offsetWidth === 0) return;
  if (autoView && cy.nodes().nonempty()) fitView();
  else cy.resize();
}).observe($("#map"));

// For looking at the map from the browser console.
Object.assign(window, { cy, crossings });

// A neighbor that is not managed is drawn as what it seems to be. All
// there is to go on is its name, and how many links it has.
const hostShapes: Record<string, string> = {
  pc: '<rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4"/>',
  camera: '<rect x="2" y="7" width="13" height="10" rx="2"/><path d="M15 10.5l6-3.5v10l-6-3.5z"/>',
  printer: '<path d="M7 8V3h10v5"/><rect x="4" y="8" width="16" height="9" rx="2"/><rect x="7" y="14" width="10" height="7"/>',
  switch: '<rect x="2" y="8" width="20" height="8" rx="2"/><path d="M6 12h.01M10 12h.01M14 12h.01M18 12h.01"/>',
  radio: '<path d="M12 20v-8M8.5 8.5a5 5 0 017 0M5.5 5.5a9 9 0 0113 0"/><circle cx="12" cy="12" r="1"/>',
  phone: '<rect x="7" y="3" width="10" height="18" rx="2"/><path d="M11 17.5h2"/>',
  other: '<rect x="5" y="5" width="14" height="14" rx="3"/><path d="M12 12h.01"/>',
};
function hostKind(n: api.Node, links: number) {
  const name = n.label.toLowerCase();
  if (n.found === "wifi") return "phone";
  if (links > 1) return "switch";
  if (/cam|cctv|video/.test(name)) return "camera";
  if (/print|prn/.test(name)) return "printer";
  if (/(^|[^a-z])ap($|[^a-z])|wifi|wlan|radio/.test(name)) return "radio";
  if (/pc|laptop|desktop|work|client|host/.test(name)) return "pc";
  return "other";
}
const hostIcon = (kind: string) =>
  "data:image/svg+xml," +
  encodeURIComponent(
    `<svg xmlns="http://www.w3.org/2000/svg" width="48" height="48" viewBox="-5 -5 34 34" fill="none" stroke="${css("--text")}" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round">${hostShapes[kind]}</svg>`,
  );

// A device is a tile with its name under it. What more there is to say
// about it is said beside the tile: the number of alarms in a badge at
// its corner, see makeBadges, and the rest when the pointer is on it.
// Colour on the tile itself is kept for what must not be missed.
const mono = "Geist Mono Variable, ui-monospace, monospace";
function applyStyle() {
  cy.style([
    {
      selector: "node",
      style: {
        shape: "rectangle",
        width: 52,
        height: 44,
        label: "data(label)",
        "text-valign": "bottom",
        "text-margin-y": 7,
        "text-wrap": "wrap",
        "font-family": mono,
        "font-size": 12,
        "font-weight": 500,
        color: css("--text"),
        "text-background-color": css("--bg"),
        "text-background-opacity": 0.85,
        "text-background-padding": "2px",
        "text-background-shape": "rectangle",
        "background-color": css("--surface"),
        "border-width": 1.5,
        "border-color": css("--text"),
      },
    },
    { selector: "node.error", style: { "border-color": css("--bad"), "border-width": 2.5 } },
    {
      selector: "node.unmanaged",
      style: {
        width: 38,
        height: 30,
        "border-width": 1.5,
        "border-style": "dashed",
        "border-color": css("--muted"),
        "font-size": 11,
        "font-weight": 400,
        color: css("--text"),
        "background-fit": "contain",
      },
    },
    ...(Object.keys(hostShapes).map((kind) => ({
      selector: `node.host-${kind}`,
      style: { "background-image": hostIcon(kind) },
    })) as cytoscape.StylesheetJsonBlock[]),
    // An Infix device is Jack, the Infix penguin, on the tile.
    {
      selector: "node.infix",
      style: {
        width: 60,
        height: 46,
        "background-image": jack,
        "background-fit": "contain",
        // The picture has an outline of its own.
        "background-opacity": 0,
        "border-width": 0,
      },
    },
    // Only the worst kind of alarm colours the device itself. The
    // others are in the badge.
    {
      selector: "node.alarm-critical",
      style: {
        "underlay-color": css("--sev-critical"),
        "underlay-opacity": 0.5,
        "underlay-padding": 7,
        "underlay-shape": "round-rectangle",
        "border-color": css("--sev-critical"),
        "border-width": 2,
      },
    },
    // The devices of a picked network, and those on the path of a VLAN
    // that is being set up, get a ring.
    { selector: "node.net", style: { "outline-width": 3, "outline-color": css("--mark"), "outline-offset": 5, "outline-opacity": 1 } },
    { selector: "node.path", style: { "outline-width": 4, "outline-color": css("--mark"), "outline-offset": 5, "outline-opacity": 1 } },
    { selector: "node:selected", style: { "border-color": css("--accent"), "border-width": 3.5 } },
    { selector: "node.infix.error", style: { "border-color": css("--bad"), "border-width": 3 } },
    { selector: "node.infix:selected", style: { "border-color": css("--accent"), "border-width": 3.5 } },
    {
      selector: "edge",
      style: {
        width: 1.75,
        "line-color": css("--text"),
        "line-opacity": 1,
        "curve-style": "bezier",
        label: "data(vlans)",
        "text-rotation": "autorotate",
        // A long list of VLANs wraps instead of asking for a long link.
        "text-wrap": "wrap",
        "text-max-width": `${labelWidth}px`,
        "source-text-offset": (e: cytoscape.EdgeSingular) => e.data("aOff") ?? portOffset,
        "target-text-offset": (e: cytoscape.EdgeSingular) => e.data("bOff") ?? portOffset,
        "font-family": mono,
        "font-size": 10,
        color: css("--muted"),
        "text-background-color": css("--bg"),
        "text-background-opacity": 1,
        "text-background-padding": "2px",
        "text-background-shape": "rectangle",
      },
    },
    // The names of the ports are many and small. They are there when
    // the map is looked at from close, and at a picked device, see
    // markPorts.
    // A network has many phones, and what their links carry would lie
    // all over each other. It is there when the phone or its link is
    // picked.
    { selector: "edge.quiet", style: { label: "" } },
    { selector: "edge.quiet.said", style: { label: "data(vlans)" } },
    { selector: "edge.ports", style: { "source-label": "data(aPort)", "target-label": "data(bPort)" } },
    { selector: "edge.wifi", style: { "line-style": "dotted", width: 2.5 } },
    // Their links are thin and pale, so that the network itself, the
    // links between what is managed, stands out from them.
    { selector: "edge.quiet", style: { width: 1.25, "line-color": css("--muted"), "line-opacity": 0.8 } },
    // The links of a picked device are drawn in the colour of what is
    // picked. That is how to see what is on an access point.
    { selector: "edge.mine", style: { "line-color": css("--accent"), "line-opacity": 1, width: 2 } },
    { selector: "edge.mismatch", style: { "line-color": css("--warn"), "line-style": "dashed", color: css("--warn"), "line-opacity": 1 } },
    // A picked link shows the ends that are left out to keep the map
    // readable, see shownPort.
    { selector: "edge:selected", style: { width: 3.5, "line-color": css("--accent"), "line-opacity": 1, "source-label": "data(aFull)", "target-label": "data(bFull)" } },
    { selector: "edge.path", style: { width: 4.5, "line-color": css("--mark"), "line-opacity": 1, color: css("--text") } },
  ]);
}
applyStyle();
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", applyStyle);
// The names on the map are drawn before the typeface is there.
document.fonts.ready.then(applyStyle);

// markPorts decides which links show the names of their ports.
const portZoom = 1.2;
function markPorts() {
  const near = cy.zoom() >= portZoom;
  cy.batch(() => {
    cy.edges().forEach((e) => {
      e.toggleClass("ports", near || e.connectedNodes(":selected").nonempty());
      e.toggleClass("said", e.selected() || e.connectedNodes(".found:selected").nonempty());
      e.toggleClass("mine", e.connectedNodes(":selected").nonempty());
    });
  });
}
let wasNear = false;
cy.on("zoom", () => {
  const near = cy.zoom() >= portZoom;
  if (near !== wasNear) {
    wasNear = near;
    markPorts();
  }
});

// The grid of dots behind the map moves and grows with it.
function placeGrid() {
  const p = cy.pan();
  let step = 24 * cy.zoom();
  while (step < 16) step *= 2;
  const map = $("#map");
  map.style.backgroundSize = `${step}px ${step}px`;
  map.style.backgroundPosition = `${p.x}px ${p.y}px`;
}
cy.on("pan zoom", placeGrid);

// The badges are not part of the drawing of the map. They lie over it,
// and are moved to their devices each time the map is drawn. At the
// upper corner is the number of alarms, in the colour of the worst. At
// the lower is a dot for a running config that is not saved to startup.
const badges: { id: string; el: HTMLElement; low: boolean }[] = [];
function makeBadges() {
  badges.length = 0;
  for (const n of topo.nodes) {
    const count = n.info?.alarms?.length ?? 0;
    if (count) {
      const b = el("span", count > 99 ? "99+" : String(count), "badge");
      b.style.setProperty("--c", `var(--sev-${alarmClass(n).slice(6)})`);
      badges.push({ id: n.id, el: b, low: false });
    }
    if (n.info?.config === "unsaved") {
      const b = el("span", "", "badge dot");
      b.style.setProperty("--c", "var(--warn)");
      badges.push({ id: n.id, el: b, low: true });
    }
  }
  $("#badges").replaceChildren(...badges.map((b) => b.el));
  placeBadges();
}
function placeBadges() {
  const scale = Math.max(0.5, Math.min(1, cy.zoom()));
  for (const b of badges) {
    const n = cy.getElementById(b.id);
    if (n.empty()) continue;
    const p = n.renderedPosition();
    const x = p.x + n.renderedWidth() / 2, y = p.y + (b.low ? 1 : -1) * (n.renderedHeight() / 2);
    b.el.style.transform = `translate(${x}px, ${y}px) translate(-50%, -50%) scale(${scale})`;
  }
}
cy.on("render", placeBadges);

// With the pointer on a device, what the map leaves out is shown
// beside it.
function showTip(n: api.Node, at: { x: number; y: number }) {
  const tip = $("#tip");
  tip.replaceChildren(el("b", n.label));
  const addrs = netLabel(n.id);
  if (addrs.length) tip.append(el("div", addrs.join("\n"), "mono"));
  else if (n.address) tip.append(el("div", n.address, "mono"));
  const i = n.info;
  const model = [i?.vendor, i?.model].filter(Boolean).join(" ");
  if (model) tip.append(el("div", model));
  if (i?.software?.version) tip.append(el("div", i.software.version));
  if (n.mac && n.mac !== n.label) tip.append(el("div", n.mac, "mono"));
  if (!n.managed) tip.append(el("div", n.found === "wifi" ? "Wifi client, not managed" : "Not managed"));
  if (n.error) tip.append(el("div", n.error, "error"));
  const a = i?.alarms ?? [];
  if (a.length) tip.append(el("div", `${a.length} ${a.length === 1 ? "alarm" : "alarms"}, worst ${a[0].severity}: ${a[0].text || a[0].type}`, `sev-${a[0].severity}`));
  if (i?.config === "unsaved") tip.append(el("div", "Config not saved to startup", "warn"));
  tip.hidden = false;
  tip.style.whiteSpace = "pre-line";
  const box = $("#mapwrap").getBoundingClientRect();
  tip.style.left = `${Math.min(at.x + 18, box.width - tip.offsetWidth - 8)}px`;
  tip.style.top = `${Math.min(at.y + 18, box.height - tip.offsetHeight - 8)}px`;
}
cy.on("mouseover", "node", (ev) => {
  const n = topo.nodes.find((x) => x.id === ev.target.id());
  if (n) showTip(n, ev.renderedPosition);
});
cy.on("mouseout pan zoom grab", () => ($("#tip").hidden = true));

// shownPort is the name of a port as the map shows it at the end of a
// link. A device that is not managed has no port name to show, only the
// MAC address it was heard from, and a network with many devices on it
// would have a pile of them around it. That end is shown when the link
// is picked, and in the panel.
function shownPort(t: api.Topology, e: api.End) {
  const port = e.port ?? "";
  const managed = t.nodes.find((n) => n.id === e.node)?.managed;
  return !managed && /^([0-9a-f]{2}:){5}[0-9a-f]{2}$/i.test(port) ? "" : port;
}

// portOffset is how far from a device the name of a port is put, along
// the link.
const portOffset = 42;

// placePortLabels moves the port name of a link further out where it
// would lie on the text under the device: the name, the addresses and
// the alarms. A link that leaves a device downwards goes right through
// that text.
function placePortLabels() {
  const at = (node: cytoscape.NodeSingular, other: cytoscape.NodeSingular, text: string) => {
    const a = node.position(), b = other.position();
    const len = Math.hypot(b.x - a.x, b.y - a.y);
    if (!text || len === 0) return portOffset;
    const dx = (b.x - a.x) / len, dy = (b.y - a.y) / len;
    // The offset is counted from where the link leaves the box.
    const edge = Math.min(node.width() / 2 / Math.max(Math.abs(dx), 1e-6), node.height() / 2 / Math.max(Math.abs(dy), 1e-6));
    const lines = String(node.data("label") ?? "").split("\n");
    const half = Math.max(...lines.map((l) => l.length)) * 3.4 + text.length * 3 + 6;
    const top = node.height() / 2, bottom = top + 11 + lines.length * 15 + 10;
    const d = edge + portOffset;
    if (dy <= 0 || Math.abs(d * dx) > half || d * dy > bottom || d * dy < top - 8) return portOffset;
    // Out below the text or out to the side of it, whichever is nearer,
    // but not past the middle of the link.
    const out = Math.min(bottom / dy, half / Math.max(Math.abs(dx), 1e-6));
    return Math.max(portOffset, Math.min(out, len / 2 - 12) - edge);
  };
  cy.batch(() => {
    cy.edges().forEach((e) => {
      const aOff = at(e.source(), e.target(), e.data("aPort")), bOff = at(e.target(), e.source(), e.data("bPort"));
      if (aOff !== e.data("aOff")) e.data("aOff", aOff);
      if (bOff !== e.data("bOff")) e.data("bOff", bOff);
    });
  });
}
// What is not managed can be taken off the map: the neighbors, the
// wifi clients and the hosts the switches have seen. A network with
// many of them is hard to read otherwise.
let others = localStorage.getItem("others") !== "hidden";
// Of what is not managed, the map can also show a part: the ones that
// match every word in the field beside the button. A word is a part of
// a MAC address, a name or an address, an SSID, the device it was found
// on, "vlan 77", or how it is known: wifi, wired or lldp. A minus in
// front of a word leaves out the ones that match it.
let only = localStorage.getItem("others-filter") ?? "";
let wanted: ((n: api.Node) => boolean) | null = null;
function sieve(t: api.Topology): ((n: api.Node) => boolean) | null {
  const words = only.toLowerCase().replace(/vlan\s+(\d)/g, "vlan:$1").split(/\s+/).filter((w) => w && w !== "-");
  if (words.length === 0) return null;
  const label = new Map(t.nodes.map((n) => [n.id, n.label.toLowerCase()]));
  // What the links of a node say about it: what is at the other end,
  // the SSID and the VLANs.
  const said = new Map<string, string[]>();
  for (const l of t.links) {
    const what = [...(l.vlans ?? []).map((v) => `vlan:${v.vid}`)];
    // A client that speaks LLDP is a neighbor, and on wifi all the same.
    if (l.wifi) what.push("wifi", (l.wifi.ssid ?? "").toLowerCase());
    for (const [me, peer] of [[l.a.node, l.b.node], [l.b.node, l.a.node]]) {
      said.set(me, [...(said.get(me) ?? []), label.get(peer) ?? "", ...what]);
    }
  }
  return (n) => {
    const mac = (n.mac ?? "").toLowerCase();
    const hay = [n.label.toLowerCase(), mac, mac.replace(/[:-]/g, ""), n.address ?? "", ...(n.addresses ?? []), n.found === "wifi" ? "wifi" : n.found === "mac" ? "wired" : "lldp", ...(said.get(n.id) ?? [])];
    return words.every((word) => {
      const not = word[0] === "-";
      const w = not ? word.slice(1) : word;
      // A VLAN is the whole number: vlan 7 is not vlan 77.
      const hit = w.startsWith("vlan:") ? hay.includes(w) : hay.some((h) => h.includes(w));
      return hit !== not;
    });
  };
}
const onMap = (n: api.Node) => n.managed || (others && (!wanted || wanted(n)));
function setOthers(show: boolean) {
  others = show;
  localStorage.setItem("others", show ? "shown" : "hidden");
  render(topo);
}
function setOnly(text: string) {
  only = text;
  localStorage.setItem("others-filter", text);
  const field = $<HTMLInputElement>("#others-filter");
  if (field.value !== text) field.value = text;
  render(topo);
}
function drawOthers() {
  const all = topo.nodes.filter((n) => !n.managed);
  const btn = $("#others");
  btn.hidden = all.length === 0;
  btn.querySelector("span")!.textContent = others ? "Hide unmanaged" : `Show unmanaged (${all.length})`;
  const field = $<HTMLInputElement>("#others-filter");
  field.hidden = all.length === 0 || !others;
  if (document.activeElement !== field) field.value = only;
  const count = $("#others-count");
  count.hidden = field.hidden || !wanted;
  count.textContent = `${all.filter(onMap).length} of ${all.length}`;
}
// spot is a place around a node that is the same every time for the
// same id.
function spot(id: string) {
  let h = 0;
  for (const c of id) h = (h * 31 + c.charCodeAt(0)) >>> 0;
  return ((h % 360) * Math.PI) / 180;
}
// placed is where every node was last, also the ones that are off the
// map for now.
const placed = new Map<string, api.Pos>();

let placing = 0;
cy.on("position", "node", () => {
  if (placing) return;
  placing = requestAnimationFrame(() => {
    placing = 0;
    placePortLabels();
  });
});

// render replaces the graph. A node keeps its place if it is on the map
// already or has a saved position. A new node lands next to a neighbor.
// Only a map with no positions at all is laid out automatically.
function render(t: api.Topology) {
  topo = t;
  askLogin();
  $("#empty").hidden = t.nodes.length > 0 || !!t.project.choose;
  $("#arrange").hidden = t.nodes.length === 0;
  // The map may have been sized before the stylesheet was applied.
  cy.resize();
  cy.nodes().forEach((n) => void placed.set(n.id(), { ...n.position() }));
  for (const id of [...placed.keys()]) if (!t.nodes.some((n) => n.id === id)) placed.delete(id);
  const pos = new Map(placed);
  for (const [id, p] of Object.entries(t.layout)) if (!pos.has(id) && t.nodes.some((n) => n.id === id)) pos.set(id, p);

  wanted = sieve(t);
  const nodes = t.nodes.filter(onMap);
  const shown = new Set(nodes.map((n) => n.id));
  const first = cy.nodes().empty();
  const fresh = nodes.filter((n) => !pos.has(n.id));
  const auto = pos.size === 0;
  if (!auto) {
    const peer = (id: string) => {
      const link = t.links.find((l) => (l.a.node === id && pos.has(l.b.node)) || (l.b.node === id && pos.has(l.a.node)));
      return link && (link.a.node === id ? link.b.node : link.a.node);
    };
    fresh.filter((n) => !n.found).forEach((n, i) => {
      const at = peer(n.id);
      const near = at ? pos.get(at)! : { x: 0, y: 0 };
      const angle = (i * 2 * Math.PI) / Math.max(fresh.length, 1) + near.x * 0.01;
      pos.set(n.id, { x: near.x + 130 * Math.cos(angle), y: near.y + 130 * Math.sin(angle) });
    });
    // A phone comes and goes, and its place is not saved. The new
    // ones are spread over the openings around what they were found
    // on, the widest getting the most, in the order of their names.
    // So they come out the same every time and do not lie on each
    // other. Many of them go in two rings.
    const groups = new Map<string, api.Node[]>();
    for (const n of fresh.filter((n) => n.found).sort((a, b) => (a.id < b.id ? -1 : 1))) {
      const at = peer(n.id) ?? "";
      groups.set(at, [...(groups.get(at) ?? []), n]);
    }
    for (const [at, group] of groups) {
      const near = pos.get(at) ?? { x: 0, y: 0 };
      const taken = t.links
        .map((l) => (l.a.node === at ? l.b.node : l.b.node === at ? l.a.node : ""))
        .filter((id) => id && pos.has(id))
        .map((id) => Math.atan2(pos.get(id)!.y - near.y, pos.get(id)!.x - near.x))
        .sort((a, b) => a - b);
      const gaps = taken.map((a, i) => ({ from: a, size: i + 1 < taken.length ? taken[i + 1] - a : taken[0] + 2 * Math.PI - a, n: 0 }));
      if (gaps.length === 0) gaps.push({ from: spot(at), size: 2 * Math.PI, n: 0 });
      for (let i = 0; i < group.length; i++) gaps.reduce((best, g) => (g.size / (g.n + 1) > best.size / (best.n + 1) ? g : best)).n++;
      const angles = gaps.flatMap((g) => Array.from({ length: g.n }, (_, j) => g.from + (g.size * (j + 1)) / (g.n + 1)));
      group.forEach((n, i) => {
        const r = group.length > 10 && i % 2 ? 175 : 115;
        pos.set(n.id, { x: near.x + r * Math.cos(angles[i]), y: near.y + r * Math.sin(angles[i]) });
      });
    }
  }

  cy.batch(() => {
    cy.elements().remove();
    cy.add(
      nodes.map((n) => ({
        group: "nodes" as const,
        data: { id: n.id, label: n.label },
        position: pos.get(n.id),
        classes: [
          !n.managed ? `unmanaged host-${hostKind(n, t.links.filter((l) => l.a.node === n.id || l.b.node === n.id).length)}` : n.error ? "error" : "",
          n.info?.driver === "infix" ? "infix" : "",
          n.found ? "found" : "",
          alarmClass(n),
        ].join(" "),
      })),
    );
    cy.add(
      // The number of a link is its place among all of them, also
      // when some are off the map.
      t.links.map((l, i) => ({ l, i })).filter(({ l }) => shown.has(l.a.node) && shown.has(l.b.node)).map(({ l, i }) => ({
        group: "edges" as const,
        data: {
          id: `l${i}`,
          key: linkKey(l),
          source: l.a.node,
          target: l.b.node,
          aPort: shownPort(t, l.a),
          bPort: shownPort(t, l.b),
          aFull: l.a.port ?? "",
          bFull: l.b.port ?? "",
          aOff: portOffset,
          bOff: portOffset,
          // Spaces in the list, so a long one can wrap onto more lines.
          vlans: [wifiText(l), passing(l).length ? `VLAN ${ranges(passing(l)).replace(/,/g, ", ")}` : ""].filter(Boolean).join(", "),
        },
        classes: [l.mismatch ? "mismatch" : "", l.wifi ? "wifi" : "", [l.a.node, l.b.node].some((id) => t.nodes.find((n) => n.id === id)?.found) ? "quiet" : ""].join(" "),
      })),
    );
  });

  placePortLabels();
  if (auto && nodes.length > 0) {
    arrange();
  } else if (fresh.length > 0 || first) {
    fitView();
    persist(cy.nodes().filter((n) => fresh.some((f) => f.id === n.id() && !f.found)));
  }
  drawOthers();

  if (selected && cy.getElementById(selected).nonempty()) cy.getElementById(selected).select();
  else selected = null;
  const edge = cy.edges().filter((e) => e.data("key") === selectedLink);
  if (selectedLink && edge.nonempty()) edge.select();
  else selectedLink = null;
  if (!topo.nets.some((n) => n.prefix === selectedNet)) selectedNet = null;
  markNet();
  markPath();
  markPorts();
  makeBadges();
  placeGrid();
  renderPanel();
  // The counts in the corner follow what was just read.
  showStatus();
}

// markPath highlights the picked ends, and the switches and links
// between them once both ends are picked.
function markPath() {
  cy.elements().removeClass("path");
  if (!vlan && !wifi?.plan) return;
  for (const e of [vlan?.a, vlan?.b]) {
    if (!e) continue;
    cy.getElementById(e.node).addClass("path");
    const host = hostOf(e);
    if (host) cy.getElementById(host.node).union(cy.getElementById(host.edge)).addClass("path");
  }
  // The plan of an SSID is shown the same way: its access points and
  // the way its VLAN goes.
  const nodes = [...(vlan?.plan?.devices ?? vlan?.route?.hops ?? []), ...(wifi?.plan?.devices ?? [])];
  const links = [...(vlan?.plan?.links ?? vlan?.route?.links ?? []), ...(wifi?.plan?.links ?? [])];
  for (const d of nodes) cy.getElementById(d.node).addClass("path");
  const same = (x: api.End, y: api.End) => x.node === y.node && (x.port ?? "") === (y.port ?? "");
  topo.links.forEach((l, i) => {
    if (links.some((p) => same(p.a, l.a) && same(p.b, l.b))) cy.getElementById(`l${i}`).addClass("path");
  });
}

// persist saves where nodes are. That goes for the hosts and other
// unmanaged neighbors too. They are known by their MAC address, which
// stays the same, and without a saved place they would land somewhere
// new on every reload.
function persist(nodes: cytoscape.NodeCollection) {
  const out: Record<string, api.Pos> = {};
  nodes.forEach((n) => void (out[n.id()] = { ...n.position() }));
  if (Object.keys(out).length > 0) api.saveLayout(out).catch(showError);
}

// crossings counts the pairs of links that cross each other, which is
// what makes a map hard to read. Links that share a device meet there
// and do not count.
function crossings() {
  const segs = cy.edges().map((e) => ({ a: e.source().id(), b: e.target().id(), p: e.source().position(), q: e.target().position() }));
  const side = (p: api.Pos, q: api.Pos, r: api.Pos) => Math.sign((q.x - p.x) * (r.y - p.y) - (q.y - p.y) * (r.x - p.x));
  let n = 0;
  for (let i = 0; i < segs.length; i++) {
    for (let j = i + 1; j < segs.length; j++) {
      const s = segs[i], t = segs[j];
      if (s.a === t.a || s.a === t.b || s.b === t.a || s.b === t.b) continue;
      if (side(s.p, s.q, t.p) !== side(s.p, s.q, t.q) && side(t.p, t.q, s.p) !== side(t.p, t.q, s.q)) n++;
    }
  }
  return n;
}

// arrange lays the whole map out. One run of a layout can come out
// tangled, so it is run a number of times from different starts, and
// the result with the fewest crossing links is kept. Among equals, the
// one that fills the map view best wins. That one is zoomed out the
// least, so its text is the largest.
function arrange() {
  if (cy.nodes().empty()) return;
  const length = (e: cytoscape.EdgeSingular) => Math.hypot(e.source().position().x - e.target().position().x, e.source().position().y - e.target().position().y);
  // How long a link has to be for what is written on it: the port name
  // at each end and the VLANs in the middle, with air between them.
  const want = (e: cytoscape.EdgeSingular) => {
    const wide = (s: unknown) => String(s ?? "").length * 5.5;
    // The two devices, the way out to each port name, half of each port
    // name, since it sits centred there, the VLANs and some air.
    return Math.max(170, 58 + 2 * 42 + (wide(e.data("aPort")) + wide(e.data("bPort"))) / 2 + Math.min(labelWidth, wide(e.data("vlans"))) + 30);
  };
  // The links are all asked to be of one length. Asking for a length
  // per link, after its text, tangles the map.
  const run = (randomize: boolean) =>
    cy
      .layout({
        name: "fcose",
        quality: "proof",
        randomize,
        animate: false,
        fit: false,
        nodeDimensionsIncludeLabels: true,
        idealEdgeLength: () => 170,
        nodeRepulsion: () => 30000,
        nodeSeparation: 130,
        edgeElasticity: () => 0.3,
        numIter: 5000,
      } as cytoscape.LayoutOptions)
      .run();

  // place scales and turns what the layout made, and puts it on the
  // map. It gives back the zoom the result can be shown at.
  //
  // The scale is the one where the tightest link between two switches
  // just has room for its text, so the map is as small as it can be.
  // There are limits to it both ways, so that one odd link does not
  // push the map apart or the devices into each other.
  //
  // A device at the end of a single link, such as a host, is left out
  // of that and moved out along its link as far as the text needs. Else
  // one host on a link with much text would make the whole map larger.
  //
  // The turn is the one that fits the shape of the map view best, so a
  // long row of switches lies along the long side of it.
  const place = () => {
    const leaf = (n: cytoscape.NodeSingular) => n.connectedEdges().length === 1;
    const inner = cy.edges().toArray().filter((e) => !leaf(e.source()) && !leaf(e.target()));
    const scale = Math.min(2.5, Math.max(0.6, ...inner.map((e) => want(e) / (length(e) || 1))));
    cy.nodes().forEach((n) => void n.position({ x: n.position().x * scale, y: n.position().y * scale }));
    cy.nodes()
      .filter(leaf)
      .forEach((n) => {
        const e = n.connectedEdges()[0];
        const from = (e.source().same(n) ? e.target() : e.source()).position();
        const len = length(e) || 1;
        // As far out as the text needs, and not much further.
        const to = Math.max(want(e), Math.min(len, 1.3 * want(e))) / len;
        n.position({ x: from.x + (n.position().x - from.x) * to, y: from.y + (n.position().y - from.y) * to });
      });
    const at = cy.nodes().map((n) => ({ n, ...n.position() }));
    const air = 200; // the devices at the rim and their labels
    let top = { zoom: 0, c: 1, s: 0 };
    for (let deg = 0; deg < 180; deg += 15) {
      const c = Math.cos((deg * Math.PI) / 180), s = Math.sin((deg * Math.PI) / 180);
      const span = (v: number[]) => Math.max(...v) - Math.min(...v) + air;
      const zoom = Math.min(cy.width() / span(at.map((p) => p.x * c - p.y * s)), cy.height() / span(at.map((p) => p.x * s + p.y * c)));
      if (zoom > top.zoom) top = { zoom, c, s };
    }
    for (const p of at) p.n.position({ x: p.x * top.c - p.y * top.s, y: p.x * top.s + p.y * top.c });
    return Math.min(1, top.zoom);
  };

  let best: { cross: number; zoom: number; pos: Map<string, api.Pos> } | null = null;
  const size = 200 * Math.sqrt(cy.nodes().length);
  for (let attempt = 0; attempt < 12; attempt++) {
    if (attempt === 0) {
      run(true); // the layout's own start
    } else {
      // A start of its own, and the layout takes it from there.
      cy.nodes().forEach((n) => void n.position({ x: Math.random() * size, y: Math.random() * size }));
      run(false);
    }
    // Counted after the placing, which moves the hosts.
    const zoom = place();
    const got = { cross: crossings(), zoom, pos: new Map<string, api.Pos>() };
    cy.nodes().forEach((n) => void got.pos.set(n.id(), { ...n.position() }));
    if (!best || got.cross < best.cross || (got.cross === best.cross && got.zoom > best.zoom)) best = got;
  }
  cy.nodes().forEach((n) => void n.position(best!.pos.get(n.id())!));
  fitView();
  persist(cy.nodes());
}

cy.on("dragfree", "node", (e) => persist(e.target));
cy.on("select unselect", "node, edge", () => {
  const sel = cy.elements(":selected");
  selected = sel.length === 1 && sel[0].isNode() ? sel[0].id() : null;
  selectedLink = sel.length === 1 && sel[0].isEdge() ? sel[0].data("key") : null;
  markPorts();
  renderPanel();
});

function el<K extends keyof HTMLElementTagNameMap>(tag: K, text?: string, cls?: string) {
  const e = document.createElement(tag);
  if (text !== undefined) e.textContent = text;
  if (cls) e.className = cls;
  return e;
}

function facts(rows: [string, string | undefined][]) {
  const dl = el("dl");
  for (const [k, v] of rows) if (v) dl.append(el("dt", k), el("dd", v, /^(Address|MAC|Serial|Also seen on)$/.test(k) ? "mono" : undefined));
  return dl;
}

// peers maps each port of a node to what is at the other end.
function peers(id: string) {
  const out = new Map<string, string>();
  const label = (e: api.End) => {
    const n = topo.nodes.find((x) => x.id === e.node);
    return (n?.label ?? e.node) + (e.port ? ` ${e.port}` : "");
  };
  for (const l of topo.links) {
    if (l.a.node === id && l.a.port) out.set(l.a.port, label(l.b));
    if (l.b.node === id && l.b.port) out.set(l.b.port, label(l.a));
  }
  return out;
}

// hostOf finds the unmanaged device plugged into a switch port, if
// LLDP has seen one.
function hostOf(e: api.End) {
  const same = (x: api.End) => x.node === e.node && x.port === e.port;
  const i = topo.links.findIndex((l) => (same(l.a) && !managed(l.b.node)) || (same(l.b) && !managed(l.a.node)));
  if (i < 0) return null;
  const l = topo.links[i];
  return { edge: `l${i}`, node: same(l.a) ? l.b.node : l.a.node };
}
const managed = (id: string) => topo.nodes.find((n) => n.id === id)?.managed ?? false;
const nodeLabel = (id: string) => topo.nodes.find((n) => n.id === id)?.label ?? id;

function endLabel(e: api.End) {
  const host = hostOf(e);
  return (host ? `${nodeLabel(host.node)} on ` : "") + `${nodeLabel(e.node)} ${e.port}`;
}

// switchPort is where an unmanaged device is plugged in, when that is
// exactly one known port on a managed switch.
function switchPort(id: string): api.End | null {
  const ends = topo.links
    .filter((l) => l.a.node === id || l.b.node === id)
    .map((l) => (l.a.node === id ? l.b : l.a))
    .filter((e) => managed(e.node) && e.port);
  return ends.length === 1 ? ends[0] : null;
}

// In VLAN mode a click on a host picks it as an end right away.
cy.on("tap", "node", (ev) => {
  const id = ev.target.id();
  if (!vlan || managed(id)) return;
  const e = switchPort(id);
  if (e && ![vlan.a, vlan.b].some((x) => x?.node === e.node && x.port === e.port)) pick(e);
});

function vlanRequest(): api.VlanRequest | null {
  const vid = Number(vlan?.vid);
  if (!vlan?.a || !vlan.b || !Number.isInteger(vid) || vid < 1 || vid > 4094) return null;
  return { a: vlan.a, b: vlan.b, vid, shortest: vlan.shortest };
}

// pick takes a port as the next end. A third pick keeps the second end
// and replaces the first, so a wrong click is easy to fix.
function pick(e: api.End) {
  if (!vlan) return;
  if (!vlan.a) vlan.a = e;
  else if (!vlan.b) vlan.b = e;
  else [vlan.a, vlan.b] = [vlan.b, e];
  vlan.route = vlan.plan = vlan.results = vlan.error = undefined;
  markPath();
  renderPanel();
  if (vlan.a && vlan.b) showRoute(vlan, vlan.a, vlan.b);
}

// showRoute marks the way between the ends right after the second pick,
// before there is a VLAN ID.
async function showRoute(v: VlanDraft, a: api.End, b: api.End) {
  let route: api.VlanRoute | undefined, error: string | undefined;
  try {
    route = await api.routeVlan(a, b, v.shortest);
  } catch (e) {
    error = e instanceof Error ? e.message : String(e);
  }
  // The user may have picked again or closed the box while waiting.
  if (vlan !== v || v.a !== a || v.b !== b) return;
  v.route = route;
  v.error = error;
  markPath();
  renderPanel();
  if (route) $<HTMLInputElement>("#vlanbox input[type=number]").focus();
}

async function vlanCall(fn: (r: api.VlanRequest) => Promise<void>) {
  const req = vlanRequest();
  if (!vlan || !req) return;
  vlan.busy = true;
  vlan.error = undefined;
  renderPanel();
  try {
    await fn(req);
  } catch (e) {
    if (vlan) vlan.error = e instanceof Error ? e.message : String(e);
  }
  if (vlan) vlan.busy = false;
  markPath();
  renderPanel();
}

const preview = () =>
  vlanCall(async (req) => {
    vlan!.plan = vlan!.results = undefined;
    // A yes was to the plan that was shown, not to the next one.
    vlan!.confirm = false;
    vlan!.plan = await api.planVlan(req);
  });

const apply = () =>
  vlanCall(async (req) => {
    const r = await api.applyVlan(req, vlan!.save, !!vlan!.confirm);
    vlan!.plan = r.plan;
    vlan!.results = r.results;
    // The port table shows bridge membership, so read the switches again.
    render(await api.refresh());
  });

function renderVlan() {
  const v = vlan!;
  const box = el("div");
  box.id = "vlanbox";
  box.append(el("h2", "New VLAN"));
  box.append(
    facts([
      ["End A", v.a ? endLabel(v.a) : "not picked"],
      ["End B", v.b ? endLabel(v.b) : "not picked"],
    ]),
  );
  if (!v.a || !v.b) box.append(el("p", "Click a host on the map to use it as an end. Or click a switch, then Pick on the port to use.", "hint"));
  else if (v.route && !v.plan) {
    const between = v.route.hops.filter((h) => h.node !== v.a!.node && h.node !== v.b!.node).map((h) => nodeLabel(h.node));
    box.append(
      el("p", between.length ? `Goes through ${between.join(", ")}. Give a VLAN ID to see the changes.` : "Give a VLAN ID to see the changes.", "hint"),
    );
    for (const w of v.route.warnings ?? []) box.append(el("p", w, "warn"));
  }

  const row = el("div", undefined, "row");
  const vid = el("input");
  vid.type = "number";
  vid.min = "1";
  vid.max = "4094";
  vid.placeholder = "VLAN ID";
  vid.value = v.vid;
  const previewBtn = el("button", "Preview");
  const ready = () => vlanRequest() !== null && !v.busy;
  previewBtn.disabled = !ready();
  previewBtn.onclick = preview;
  vid.oninput = () => {
    v.vid = vid.value;
    // A plan for another VLAN ID must not be applied.
    if (v.plan) {
      v.plan = v.results = undefined;
      markPath();
      renderPanel();
      $<HTMLInputElement>("#vlanbox input[type=number]").focus();
      return;
    }
    previewBtn.disabled = !ready();
  };
  vid.onkeydown = (e) => {
    if (e.key === "Enter" && ready()) preview();
  };
  const close = el("button", "Close");
  close.onclick = () => {
    vlan = null;
    markPath();
    renderPanel();
  };
  row.append(vid, previewBtn, close);
  box.append(row);

  // Redundant links are included unless this is ticked.
  const only = el("label", undefined, "hint");
  const tick = el("input");
  tick.type = "checkbox";
  tick.checked = v.shortest;
  tick.onchange = () => {
    v.shortest = tick.checked;
    v.route = v.plan = v.results = v.error = undefined;
    markPath();
    renderPanel();
    if (v.a && v.b) showRoute(v, v.a, v.b);
  };
  only.append(tick, " Shortest path only, leave redundant links out");
  box.append(only);

  if (v.busy) box.append(el("p", "Working…", "hint"));
  if (v.error) box.append(el("p", v.error, "error"));

  if (v.plan) {
    for (const d of v.plan.devices) {
      const res = v.results?.find((r) => r.node === d.node);
      box.append(el("h3", d.label + (res ? `: ${res.status}${res.saved ? ", saved" : ""}` : "")));
      if (res?.error) box.append(el("p", res.error, "error"));
      if (res?.saveError) box.append(el("p", `Not saved to startup: ${res.saveError}`, "error"));
      if (d.error) box.append(el("p", d.error, "error"));
      else if (d.changes.length === 0) box.append(el("p", "Nothing to change.", "hint"));
      else {
        const ul = el("ul");
        for (const c of d.changes) ul.append(el("li", c));
        box.append(ul);
      }
      for (const w of d.warnings ?? []) box.append(el("p", w, "warn"));
    }
    for (const w of v.plan.warnings ?? []) box.append(el("p", w, "warn"));
    if (!v.results) {
      if (!v.plan.ok) {
        box.append(el("p", "Nothing can be applied until the errors above are gone.", "error"));
      } else if (v.plan.devices.some((d) => d.changes.length > 0)) {
        const n = v.plan.devices.length;
        const row = el("div", undefined, "row");
        const applyBtn = el("button", `Apply to ${n} ${n === 1 ? "switch" : "switches"}`);
        const ready = () => !v.busy && (!v.plan?.dangerous || !!v.confirm);
        applyBtn.disabled = !ready();
        applyBtn.onclick = apply;
        if (v.plan.dangerous) {
          const sure = el("label");
          const tick = el("input");
          tick.type = "checkbox";
          tick.checked = !!v.confirm;
          tick.onchange = () => {
            v.confirm = tick.checked;
            applyBtn.disabled = !ready();
          };
          sure.append(tick, " I understand that this cuts the tool off from a switch");
          box.append(sure);
        }
        const label = el("label");
        const save = el("input");
        save.type = "checkbox";
        save.checked = v.save;
        save.onchange = () => (v.save = save.checked);
        label.append(save, " Save to startup");
        row.append(applyBtn, label);
        box.append(row);
      }
    }
  }
  return box;
}

// linkText is the Link column. A port with nothing plugged in says down
// or lower-layer-down depending on the hardware, which is the same
// thing to the reader.
function linkText(p: api.Interface) {
  if (p.adminStatus === "down") return "disabled";
  if (["down", "lower-layer-down", "not-present"].includes(p.operStatus)) return "no link";
  return p.operStatus;
}

const speedText = (p?: api.Interface) =>
  p?.speed ? (p.speed >= 1000 ? `${p.speed / 1000} Gbit/s` : `${p.speed} Mbit/s`) + (p.duplex ? `, ${p.duplex} duplex` : "") : undefined;

// renderLink shows what each end of a link reports: state, speed,
// spanning tree, and how every VLAN is carried.
function renderLink(panel: HTMLElement, l: api.Link) {
  const ends = [l.a, l.b].map((e) => {
    const node = topo.nodes.find((n) => n.id === e.node);
    return { e, node, label: node?.label ?? e.node, port: node?.info?.interfaces.find((p) => p.name === e.port) };
  });
  panel.append(el("h2", ends.map((x) => x.label + (x.e.port ? ` ${x.e.port}` : "")).join(" to ")));
  for (const x of ends) {
    panel.append(el("h3", x.label + (x.e.port ? ` ${x.e.port}` : "")));
    if (!x.node?.managed) panel.append(el("p", "Not managed, nothing is read from this end.", "hint"));
    else if (!x.port) panel.append(el("p", x.e.port ? "The port could not be read." : "The port on this end is not known.", "hint"));
    else
      panel.append(
        facts([
          ["Link", x.port.operStatus],
          ["Speed", speedText(x.port)],
          ["Bridge", x.port.bridge],
          ["Spanning tree", x.port.stp],
        ]),
      );
  }

  if (l.wifi) {
    const mbit = (k?: number) => (k ? `${k / 1000} Mbit/s` : undefined);
    panel.append(el("h3", "Wifi"));
    panel.append(facts([["Kind", l.wifi.kind === "mesh" ? "mesh" : "station on access point"], ["Network", l.wifi.ssid]]));
    [l.wifi.a, l.wifi.b].forEach((r, i) => {
      if (!r) return;
      panel.append(
        facts([
          [`Seen by ${ends[i].label}`, r.signal ? `${r.signal} dBm` : "no signal reported"],
          ["Receives at", mbit(r.rxSpeed)],
          ["Sends at", mbit(r.txSpeed)],
        ]),
      );
    });
  }

  panel.append(el("h3", "VLANs"));
  if (!l.vlans?.length) {
    panel.append(el("p", ends.some((x) => x.port) ? "No VLAN is set on this link." : "Unknown.", "hint"));
    return;
  }
  const table = el("table");
  const head = el("tr");
  head.append(el("th", "VLAN"), el("th", ends[0].label), el("th", ends[1].label));
  table.append(head);
  for (const v of l.vlans) {
    const tr = el("tr");
    // A port with no VLANs at all is a plain port, which takes
    // untagged frames as they are. That is different from a port
    // that has VLANs but lacks this one.
    const cell = (mode: string | undefined, p?: api.Interface) =>
      el("td", mode ?? (!p ? "unknown" : p.vlans?.length ? "missing" : "plain port"), mode ? "" : "hint");
    tr.append(el("td", String(v.vid)), cell(v.a, ends[0].port), cell(v.b, ends[1].port));
    if (v.mismatch) tr.className = "warn";
    table.append(tr);
  }
  panel.append(table);
  if (l.mismatch) panel.append(el("p", "The marked VLANs do not get across this link. A VLAN passes when both ends carry it the same way, or when it is untagged towards a port with no VLANs.", "warn"));
}

// renderNets is the overview shown with nothing selected: every IP
// network and the devices on it. A click on a network marks its
// devices on the map and lists their addresses.
// The views. The map is one way to look at the network. The lists are
// the others: every device, every alarm and every IP network, to sort
// and to read. What is picked in a list is picked on the map too.
type View = "map" | "devices" | "alarms" | "networks";
let view: View = "map";
function setView(v: View) {
  view = v;
  $("main").dataset.view = v;
  // The view is in the address, so that a reload keeps it.
  history.replaceState(null, "", v === "map" ? location.pathname : `#${v}`);
  document.querySelectorAll<HTMLElement>("#rail .view").forEach((b) => b.classList.toggle("on", b.dataset.view === v));
  if (v === "map") {
    cy.resize();
    if (autoView) fitView();
  }
  drawViews();
}
document.querySelectorAll<HTMLElement>("#rail .view").forEach((b) => b.addEventListener("click", () => setView(b.dataset.view as View)));

// goTo picks a device, on the map when that is where the user is or
// asked to be.
function goTo(id: string, onMap = false) {
  if (onMap && view !== "map") setView("map");
  cy.elements().unselect();
  const n = cy.getElementById(id);
  n.select();
  if (view === "map" && n.nonempty()) {
    autoView = false;
    cy.animate({ center: { eles: n }, zoom: Math.max(cy.zoom(), 1) }, { duration: 250 });
  }
}

const sevRank = (s?: string) => {
  const i = ["critical", "major", "minor", "warning"].indexOf(s ?? "");
  return i < 0 ? 4 : i;
};
function pill(text: string, colour: string) {
  const p = el("span", text, "pill");
  p.style.setProperty("--c", colour);
  return p;
}

let devSort = { key: "Name", up: true };
function drawDevices() {
  const words = $<HTMLInputElement>("#dev-filter").value.trim().toLowerCase().split(/\s+/).filter(Boolean);
  const state = (n: api.Node) => (topo.locked.includes(n.id) ? "not logged in" : n.error ? "unreachable" : "ok");
  const cols: [string, (n: api.Node) => string | number][] = [
    ["Name", (n) => n.label],
    ["Address", (n) => n.address ?? ""],
    ["Model", (n) => [n.info?.vendor, n.info?.model].filter(Boolean).join(" ")],
    ["Software", (n) => n.info?.software?.version ?? ""],
    ["Alarms", (n) => n.info?.alarms?.length ?? 0],
    ["Config", (n) => (n.info?.config === "unsaved" ? "not saved" : n.info ? "saved" : "")],
    ["State", state],
  ];
  const col = cols.find((c) => c[0] === devSort.key) ?? cols[0];
  const rows = topo.nodes
    .filter((n) => n.managed)
    .filter((n) => {
      const hay = cols.map((c) => String(c[1](n))).join(" ").toLowerCase();
      return words.every((w) => hay.includes(w));
    })
    .sort((a, b) => {
      const x = col[1](a), y = col[1](b);
      const d = typeof x === "number" && typeof y === "number" ? x - y : String(x).localeCompare(String(y), undefined, { numeric: true });
      return (devSort.up ? d : -d) || a.label.localeCompare(b.label, undefined, { numeric: true });
    });
  const table = el("table");
  const head = el("tr");
  for (const [name] of cols) {
    const th = el("th", name + (name === devSort.key ? (devSort.up ? " ↑" : " ↓") : ""), "sort");
    th.onclick = () => {
      // Numbers are most wanted with the largest first.
      devSort = { key: name, up: devSort.key === name ? !devSort.up : name !== "Alarms" };
      drawDevices();
    };
    head.append(th);
  }
  table.append(head);
  for (const n of rows) {
    const tr = el("tr", undefined, "pick" + (n.id === selected ? " open" : ""));
    const a = n.info?.alarms ?? [];
    const alarms = el("td");
    if (a.length) alarms.append(pill(String(a.length), `var(--sev-${alarmClass(n).slice(6)})`));
    const config = el("td");
    if (n.info) config.append(n.info.config === "unsaved" ? pill("not saved", "var(--warn)") : el("span", "saved", "hint"));
    const st = state(n);
    const status = el("td");
    status.append(st === "ok" ? pill("ok", "var(--ok)") : pill(st, st === "unreachable" ? "var(--bad)" : "var(--warn)"));
    if (st === "unreachable") status.title = n.error ?? "";
    tr.append(el("td", n.label), el("td", n.address ?? "", "mono"), el("td", String(cols[2][1](n))), el("td", n.info?.software?.version ?? ""), alarms, config, status);
    tr.onclick = () => goTo(n.id);
    tr.ondblclick = () => goTo(n.id, true);
    table.append(tr);
  }
  const out = $("#devices-table");
  out.replaceChildren(table);
  if (rows.length === 0) out.append(el("p", words.length ? "No device fits that." : "No devices yet.", "hint"));
}
$("#dev-filter").addEventListener("input", drawDevices);

function drawAlarms() {
  const all = alarmNodes()
    .flatMap((n) => n.info!.alarms!.map((a) => ({ n, a })))
    .sort((x, y) => sevRank(x.a.severity) - sevRank(y.a.severity) || String(y.a.since ?? "").localeCompare(String(x.a.since ?? "")));
  const count = $("#alarm-count");
  count.hidden = all.length === 0;
  count.textContent = String(all.length);
  if (all.length) count.style.setProperty("--c", `var(--sev-${sevRank(all[0].a.severity) < 4 ? all[0].a.severity : "indeterminate"})`);
  const out = $("#alarms-table");
  if (all.length === 0) {
    out.replaceChildren(el("p", "No alarms.", "hint"));
    return;
  }
  const table = el("table");
  const head = el("tr");
  head.append(el("th", "Severity"), el("th", "Device"), el("th", "Alarm"), el("th", "Since"));
  table.append(head);
  for (const { n, a } of all) {
    const tr = el("tr", undefined, "pick" + (n.id === selected ? " open" : ""));
    const sev = el("td");
    sev.append(pill(a.severity, `var(--sev-${sevRank(a.severity) < 4 ? a.severity : "indeterminate"})`));
    const since = a.since ? new Date(a.since) : null;
    tr.append(sev, el("td", n.label), el("td", a.text || `${a.type}${a.resource ? " on " + a.resource : ""}`), el("td", since && !isNaN(since.getTime()) ? since.toLocaleString() : "", "hint"));
    tr.onclick = () => goTo(n.id);
    tr.ondblclick = () => goTo(n.id, true);
    table.append(tr);
  }
  out.replaceChildren(table);
}

function drawNetworks() {
  const add = $("#networks-add");
  add.replaceChildren();
  if (!net) {
    const btn = el("button", "New network on a VLAN");
    btn.onclick = () => {
      net = { vid: "", prefix: "", skip: new Set(), save: false };
      renderPanel();
    };
    add.append(btn);
  }
  const out = $("#networks-table");
  if (topo.nets.length === 0) {
    out.replaceChildren(el("p", "No device has an IP address yet.", "hint"));
    return;
  }
  const table = el("table");
  const head = el("tr");
  head.append(el("th", "Network"), el("th", "Devices"));
  table.append(head);
  for (const n of topo.nets) {
    const open = n.prefix === selectedNet;
    const tr = el("tr", undefined, "pick" + (open ? " open" : ""));
    const names = [...new Set(n.members.map((m) => nodeLabel(m.node)))];
    tr.append(el("td", n.prefix, "mono"), el("td", open || names.length <= 6 ? names.join(", ") : `${names.length} devices`));
    tr.onclick = () => {
      selectedNet = open ? null : n.prefix;
      markNet();
      renderPanel();
    };
    table.append(tr);
    if (!open) continue;
    for (const m of n.members) {
      const sub = el("tr", undefined, "sub");
      sub.append(el("td", m.address, "mono"), el("td", `${nodeLabel(m.node)} ${m.port}`));
      table.append(sub);
    }
  }
  out.replaceChildren(table);
}

function drawViews() {
  drawAlarms();
  if (view === "devices") drawDevices();
  if (view === "networks") drawNetworks();
}

// net is the IP network being put on a VLAN, or null. The switches that
// carry the VLAN are offered, and each one that is ticked gets a VLAN
// interface on its bridge and the next free address.
interface NetDraft {
  vid: string;
  prefix: string;
  skip: Set<string>; // switches the user unticked
  save: boolean;
  plan?: api.NetworkPlan;
  results?: api.NetworkResult[];
  busy?: boolean;
  error?: string;
}
let net: NetDraft | null = null;

// carriers is the managed switches that have the VLAN on some port.
function carriers(vid: number) {
  return topo.nodes.filter((n) => n.managed && n.info?.interfaces.some((p) => p.vlans?.some((v) => v.vid === vid)));
}

function netRequest(): api.NetworkRequest | null {
  const vid = Number(net?.vid);
  if (!net || !Number.isInteger(vid) || vid < 1 || vid > 4094 || !net.prefix.includes("/")) return null;
  const nodes = carriers(vid).filter((n) => !net!.skip.has(n.id)).map((n) => n.id);
  return nodes.length ? { vid, prefix: net.prefix.trim(), nodes } : null;
}

async function netCall(fn: (r: api.NetworkRequest) => Promise<void>) {
  const req = netRequest();
  if (!net || !req) return;
  net.busy = true;
  net.error = undefined;
  renderPanel();
  try {
    await fn(req);
  } catch (e) {
    if (net) net.error = e instanceof Error ? e.message : String(e);
  }
  if (net) net.busy = false;
  renderPanel();
}

function renderNet() {
  const n = net!;
  const box = el("div");
  box.id = "netbox";
  box.append(el("h2", "IP network on a VLAN"));

  // Typing redraws only what depends on it, so the field keeps focus.
  const redraw = (keep: string) => {
    n.plan = n.results = undefined;
    renderPanel();
    $<HTMLInputElement>(`#netbox input[name=${keep}]`).focus();
  };
  const row = el("div", undefined, "row");
  const vid = el("input");
  vid.type = "number";
  vid.name = "vid";
  vid.min = "1";
  vid.max = "4094";
  vid.placeholder = "VLAN ID";
  vid.value = n.vid;
  vid.onchange = () => {
    n.vid = vid.value;
    n.skip.clear();
    redraw("prefix");
  };
  const prefix = el("input");
  prefix.name = "prefix";
  prefix.placeholder = "Network, 10.10.0.0/24";
  prefix.value = n.prefix;
  prefix.oninput = () => {
    n.prefix = prefix.value;
    if (n.plan || n.results) redraw("prefix");
    else previewBtn.disabled = !netRequest() || !!n.busy;
  };
  const previewBtn = el("button", "Preview");
  previewBtn.disabled = !netRequest() || !!n.busy;
  previewBtn.onclick = () =>
    netCall(async (req) => {
      n.plan = n.results = undefined;
      n.plan = await api.planNetwork(req);
    });
  const close = el("button", "Close");
  close.onclick = () => {
    net = null;
    renderPanel();
  };
  row.append(vid, prefix);
  box.append(row);

  const num = Number(n.vid);
  if (n.vid && Number.isInteger(num)) {
    const list = carriers(num);
    if (list.length === 0) {
      box.append(el("p", `No switch carries VLAN ${num}. Create the VLAN first, with New VLAN.`, "hint"));
    } else if (!n.plan) {
      box.append(el("p", `These switches carry VLAN ${num}. Each one that is ticked gets an interface vlan${num} on its bridge and the next free address.`, "hint"));
      for (const node of list) {
        const label = el("label");
        const tick = el("input");
        tick.type = "checkbox";
        tick.checked = !n.skip.has(node.id);
        tick.onchange = () => {
          if (tick.checked) n.skip.delete(node.id);
          else n.skip.add(node.id);
          previewBtn.disabled = !netRequest() || !!n.busy;
        };
        label.append(tick, " " + node.label);
        box.append(label);
      }
    }
  } else {
    box.append(el("p", "Give the VLAN the network is for, and the network.", "hint"));
  }

  if (n.busy) box.append(el("p", "Working…", "hint"));
  if (n.error) box.append(el("p", n.error, "error"));

  const actions = el("div", undefined, "row");
  actions.append(previewBtn);
  if (n.plan) {
    for (const d of n.plan.devices) {
      const res = n.results?.find((r) => r.node === d.node);
      box.append(el("h3", d.label + (d.address ? ` ${d.address}` : "") + (res ? `: ${res.status}${res.saved ? ", saved" : ""}` : "")));
      if (res?.error) box.append(el("p", res.error, "error"));
      if (res?.saveError) box.append(el("p", `Not saved to startup: ${res.saveError}`, "error"));
      if (d.error) box.append(el("p", d.error, "error"));
      else if (d.changes.length === 0) box.append(el("p", "Nothing to change.", "hint"));
      else {
        const ul = el("ul");
        for (const c of d.changes) ul.append(el("li", c));
        box.append(ul);
      }
    }
    if (!n.results) {
      if (!n.plan.ok) box.append(el("p", "Nothing can be applied until the errors above are gone.", "error"));
      else if (n.plan.devices.some((d) => d.changes.length > 0)) {
        const count = n.plan.devices.length;
        const apply = el("button", `Apply to ${count} ${count === 1 ? "switch" : "switches"}`);
        apply.disabled = !!n.busy;
        apply.onclick = () =>
          netCall(async (req) => {
            const r = await api.applyNetwork(req, n.save);
            n.plan = r.plan;
            n.results = r.results;
            render(await api.getTopology());
          });
        const label = el("label");
        const save = el("input");
        save.type = "checkbox";
        save.checked = n.save;
        save.onchange = () => (n.save = save.checked);
        label.append(save, " Save to startup");
        actions.append(apply, label);
      }
    }
  }
  actions.append(close);
  box.append(actions);
  return box;
}

// wifi is the SSID being set up, or null. What is not touched follows
// what is picked: the bands are the ones the radios are set to, and
// roaming is on when there is more than one access point.
interface WifiDraft {
  ssid: string;
  skip: Set<string>; // access points the user unticked
  bands: Set<string> | null;
  names: Record<string, string>; // the interface to make, by band
  passphrase: string;
  security: string;
  roaming: boolean | null;
  steering: boolean;
  vid: string;
  vids: Record<string, string>; // another VLAN, by access point
  uplinkNode: string;
  uplinkPort: string;
  uplinkTagged: boolean;
  redundant: boolean;
  save: boolean;
  confirm: boolean;
  plan?: api.WifiPlan;
  results?: api.NetworkResult[];
  busy?: boolean;
  error?: string;
}
let wifi: WifiDraft | null = null;

const wifiBands = ["2.4GHz", "5GHz", "6GHz"];

// radioNodes is the managed devices that have a wifi radio.
function radioNodes() {
  return topo.nodes.filter((n) => n.managed && n.info?.radios?.length);
}

// The bands a device can send on: what its radios are set to, and what
// a radio that is not set to anything can do.
function bandsOf(n: api.Node, setOnly = false) {
  const out = new Set<string>();
  for (const r of n.info?.radios ?? []) {
    if (r.band) out.add(r.band);
    else if (!setOnly) for (const b of r.bands ?? []) out.add(b);
  }
  return out;
}

// The bands a device has the SSID on already.
function ssidBands(n: api.Node, ssid: string) {
  const out = new Set<string>();
  for (const i of n.info?.interfaces ?? []) {
    if (i.wifi?.mode !== "access-point" || i.wifi.ssid !== ssid) continue;
    const band = n.info?.radios?.find((r) => r.name === i.wifi!.phy)?.band;
    if (band) out.add(band);
  }
  return out;
}

function wifiState(w: WifiDraft) {
  const aps = radioNodes().filter((n) => !w.skip.has(n.id));
  const can = wifiBands.filter((b) => aps.some((n) => bandsOf(n).has(b)));
  const set = can.filter((b) => aps.some((n) => bandsOf(n, true).has(b)));
  const bands = can.filter((b) => (w.bands ?? new Set(set.length ? set : can)).has(b));
  const ssid = w.ssid.trim();
  // Steering is between two bands of one device.
  const steer = aps.some((n) => {
    const on = new Set([...ssidBands(n, ssid), ...bands.filter((b) => bandsOf(n).has(b))]);
    return on.has("2.4GHz") && on.size > 1;
  });
  const known = aps.length > 0 && aps.every((n) => ssidBands(n, ssid).size > 0);
  return { aps, can, bands, steer, known, roaming: w.roaming ?? aps.length > 1 };
}

function wifiRequest(): api.WifiRequest | null {
  const w = wifi;
  if (!w) return null;
  const st = wifiState(w);
  const ssid = w.ssid.trim();
  if (!ssid || !st.aps.length || !st.bands.length) return null;
  const num = (text: string) => {
    const v = Number(text);
    return text !== "" && Number.isInteger(v) && v >= 1 && v <= 4094 ? v : null;
  };
  const req: api.WifiRequest = { ssid, nodes: st.aps.map((n) => n.id), bands: st.bands, roaming: st.roaming, steering: st.steer && w.steering };
  for (const b of st.bands) {
    const name = (w.names[b] ?? "").trim();
    if (name) (req.names ??= {})[b] = name;
  }
  if (w.passphrase) req.passphrase = w.passphrase;
  if (w.security) req.security = w.security;
  if (w.vid !== "") {
    const vid = num(w.vid);
    if (vid === null) return null;
    req.vid = vid;
  }
  for (const n of st.aps) {
    const text = w.vids[n.id] ?? "";
    if (text === "") continue;
    const vid = num(text);
    if (vid === null) return null;
    if (vid !== req.vid) (req.vids ??= {})[n.id] = vid;
  }
  if (w.uplinkNode && w.uplinkPort && (req.vid || req.vids)) {
    req.uplink = { node: w.uplinkNode, port: w.uplinkPort };
    req.uplinkTagged = w.uplinkTagged;
    req.redundant = w.redundant;
  }
  return req;
}

async function wifiCall(fn: (r: api.WifiRequest) => Promise<void>) {
  const req = wifiRequest();
  if (!wifi || !req) return;
  wifi.busy = true;
  wifi.error = undefined;
  renderPanel();
  try {
    await fn(req);
  } catch (e) {
    if (wifi) wifi.error = e instanceof Error ? e.message : String(e);
  }
  if (wifi) wifi.busy = false;
  markPath();
  renderPanel();
}

function renderWifi() {
  const w = wifi!;
  const st = wifiState(w);
  const box = el("div");
  box.id = "wifibox";
  box.append(el("h2", "New SSID"));

  const previewBtn = el("button", "Preview");
  const ready = () => wifiRequest() !== null && !w.busy;
  // A plan is for what was asked. When that changes the plan goes.
  // Typing redraws only when there is a plan to take away, so the
  // field keeps the focus.
  const changed = (keep?: string) => {
    const had = !!(w.plan || w.results || w.error);
    w.plan = w.results = w.error = undefined;
    w.confirm = false;
    if (!keep || had) {
      markPath();
      renderPanel();
      if (keep) $<HTMLInputElement>(`#wifibox [name=${keep}]`).focus();
    } else previewBtn.disabled = !ready();
  };
  const field = (label: string, ...inputs: HTMLElement[]) => {
    const f = el("label", label, "field");
    if (inputs.length === 1) f.append(inputs[0]);
    else {
      const pair = el("span", undefined, "pair");
      pair.append(...inputs);
      f.append(pair);
    }
    return f;
  };
  const text = (name: "ssid" | "passphrase" | "vid", placeholder: string) => {
    const i = el("input");
    i.name = name;
    i.placeholder = placeholder;
    i.value = w[name];
    i.autocomplete = "off";
    i.spellcheck = false;
    i.oninput = () => {
      w[name] = i.value;
      changed(name);
    };
    i.onkeydown = (e) => {
      if (e.key === "Enter" && ready()) previewBtn.click();
    };
    return i;
  };
  const tick = (label: string, on: boolean, set: (on: boolean) => void, cls?: string) => {
    const l = el("label", undefined, cls);
    const t = el("input");
    t.type = "checkbox";
    t.checked = on;
    t.onchange = () => {
      set(t.checked);
      changed();
    };
    l.append(t, " " + label);
    return l;
  };

  const all = radioNodes();
  if (all.length === 0) {
    box.append(el("p", "No device with a wifi radio is known.", "hint"));
  } else {
    // The SSIDs that are there can be picked, to put one on more
    // access points or one more band.
    const ssid = text("ssid", "Name of the network");
    const names = el("datalist");
    names.id = "ssids";
    const known = new Set(all.flatMap((n) => (n.info?.interfaces ?? []).filter((i) => i.wifi?.mode === "access-point" && i.wifi.ssid).map((i) => i.wifi!.ssid!)));
    for (const s of [...known].sort()) names.append(new Option(s));
    ssid.setAttribute("list", "ssids");
    // What depends on the SSID is drawn when it is typed in full.
    ssid.onchange = () => renderPanel();
    const pass = text("passphrase", st.known ? "Empty keeps the one in use" : "8 to 63 characters");
    pass.type = "password";
    const sec = el("select");
    sec.name = "security";
    for (const [value, label] of [
      ["", st.known ? "As it is" : "Automatic"],
      ["wpa2-wpa3-personal", "WPA2 and WPA3"],
      ["wpa3-personal", "WPA3 only"],
      ["wpa2-personal", "WPA2 only"],
      ["open", "Open, no passphrase"],
    ])
      sec.append(new Option(label, value));
    sec.value = w.security;
    sec.onchange = () => {
      w.security = sec.value;
      changed();
    };
    box.append(names, field("SSID", ssid), field("Passphrase", pass), field("Security", sec));

    // Each band is an interface of its own on a device, so each can
    // be given its own name.
    box.append(el("h4", "Bands, and the interface to make for each"));
    for (const b of st.can) {
      const row = el("div", undefined, "ap");
      const on = st.bands.includes(b);
      row.append(
        tick(b.replace("GHz", " GHz"), on, (ticked) => {
          w.bands = new Set(st.bands);
          if (ticked) w.bands.add(b);
          else w.bands.delete(b);
        }),
      );
      if (on) {
        const name = el("input");
        name.name = `name-${b.replace(/\W/g, "")}`;
        name.placeholder = "Next free wifiN";
        name.title = `The interface for ${b.replace("GHz", " GHz")}. Where the name is taken, the next free one is used`;
        name.autocomplete = "off";
        name.spellcheck = false;
        name.value = w.names[b] ?? "";
        name.oninput = () => {
          w.names[b] = name.value;
          changed(name.name);
        };
        row.append(name);
      }
      box.append(row);
    }

    box.append(el("h4", "Access points"));
    for (const n of all) {
      const row = el("div", undefined, "ap");
      const has = [...ssidBands(n, w.ssid.trim())];
      const what = [...bandsOf(n)].sort().join(", ").replace(/GHz/g, " GHz") + (has.length ? `. Has it on ${has.join(", ").replace(/GHz/g, " GHz")}` : "");
      const l = tick(n.label, !w.skip.has(n.id), (on) => (on ? w.skip.delete(n.id) : w.skip.add(n.id)));
      l.append(el("span", " " + what));
      row.append(l);
      // Another VLAN than the others, for an access point that is
      // somewhere the VLANs are different.
      if (w.vid !== "" && !w.skip.has(n.id) && st.aps.length > 1) {
        const own = el("input");
        own.type = "number";
        own.min = "1";
        own.max = "4094";
        own.name = `vid-${n.id}`;
        own.placeholder = `VLAN ${w.vid}`;
        own.title = "Another VLAN on this access point";
        own.value = w.vids[n.id] ?? "";
        own.oninput = () => {
          w.vids[n.id] = own.value;
          changed(own.name);
        };
        row.append(own);
      }
      box.append(row);
    }

    box.append(el("h4", "Clients"));
    box.append(tick("Roam between the access points without logging in again", st.roaming, (on) => (w.roaming = on)));
    if (st.steer) box.append(tick("Steer clients that can from 2.4 GHz to the higher band", w.steering, (on) => (w.steering = on)));

    const vid = text("vid", "None, the bridge as it is");
    vid.type = "number";
    vid.min = "1";
    vid.max = "4094";
    // The uplink and the VLAN of each access point come with a VLAN.
    vid.onchange = () => renderPanel();
    box.append(field("VLAN", vid));
    if (w.vid !== "") {
      const node = el("select");
      node.append(new Option("No uplink", ""));
      for (const n of topo.nodes.filter((n) => n.managed && n.info)) node.append(new Option(n.label, n.id));
      node.value = w.uplinkNode;
      node.onchange = () => {
        w.uplinkNode = node.value;
        w.uplinkPort = "";
        changed();
      };
      const port = el("select");
      port.append(new Option("Port", ""));
      const up = topo.nodes.find((n) => n.id === w.uplinkNode);
      for (const p of up?.info?.interfaces ?? []) if (p.type === "ethernet") port.append(new Option(p.name));
      port.value = w.uplinkPort;
      port.disabled = !up;
      port.onchange = () => {
        w.uplinkPort = port.value;
        changed();
      };
      box.append(field("Uplink", node, port));
      // Tagged is for a port that has other VLANs too, as the one to
      // a router usually has. Untagged makes it an access port.
      if (up) {
        const how = el("select");
        how.append(new Option("Tagged", "tagged"), new Option("Untagged", "untagged"));
        how.value = w.uplinkTagged ? "tagged" : "untagged";
        how.onchange = () => {
          w.uplinkTagged = how.value === "tagged";
          changed();
        };
        box.append(field("On the uplink", how));
        box.append(tick("Also on redundant links. Where they make a loop, spanning tree is turned on", w.redundant, (on) => (w.redundant = on), "hint"));
      }
      box.append(
        el(
          "p",
          "The uplink is the port the VLAN is taken to from every access point, through the switches on the way. Without one the VLAN is only put on the access points. The clients are always untagged.",
          "hint",
        ),
      );
    }
  }

  if (w.busy) box.append(el("p", "Working…", "hint"));
  if (w.error) box.append(el("p", w.error, "error"));

  const actions = el("div", undefined, "row");
  previewBtn.disabled = !ready();
  previewBtn.onclick = () =>
    wifiCall(async (req) => {
      w.plan = w.results = undefined;
      w.confirm = false;
      w.plan = await api.planWifi(req);
    });
  actions.append(previewBtn);
  if (w.plan) {
    for (const d of w.plan.devices) {
      const res = w.results?.find((r) => r.node === d.node);
      const on = (d.interfaces ?? []).map((i) => `${i.name} ${i.band.replace("GHz", " GHz")}`).join(", ");
      box.append(el("h3", d.label + (on ? `, ${on}` : d.ap ? "" : `, carries VLAN ${d.vid}`) + (res ? `: ${res.status}${res.saved ? ", saved" : ""}` : "")));
      if (res?.error) box.append(el("p", res.error, "error"));
      if (res?.saveError) box.append(el("p", `Not saved to startup: ${res.saveError}`, "error"));
      if (d.error) box.append(el("p", d.error, "error"));
      else if (d.changes.length === 0) box.append(el("p", "Nothing to change.", "hint"));
      else {
        const ul = el("ul");
        for (const c of d.changes) ul.append(el("li", c));
        box.append(ul);
      }
      for (const warning of d.warnings ?? []) box.append(el("p", warning, "warn"));
    }
    for (const warning of w.plan.warnings ?? []) box.append(el("p", warning, "warn"));
    if (!w.results) {
      if (!w.plan.ok) box.append(el("p", "Nothing can be applied until the errors above are gone.", "error"));
      else if (w.plan.devices.some((d) => d.changes.length > 0)) {
        const count = w.plan.devices.length;
        const apply = el("button", `Apply to ${count} ${count === 1 ? "device" : "devices"}`);
        const sure = () => !w.busy && (!w.plan?.dangerous || w.confirm);
        apply.disabled = !sure();
        apply.onclick = () =>
          wifiCall(async (req) => {
            const r = await api.applyWifi(req, w.save, w.confirm);
            w.plan = r.plan;
            w.results = r.results;
            // The passphrase is on the devices now, and not kept here.
            w.passphrase = "";
            render(await api.getTopology());
          });
        if (w.plan.dangerous) {
          const l = el("label");
          const t = el("input");
          t.type = "checkbox";
          t.checked = w.confirm;
          t.onchange = () => {
            w.confirm = t.checked;
            apply.disabled = !sure();
          };
          l.append(t, " I understand that this cuts the tool off from a device");
          box.append(l);
        }
        const label = el("label");
        const save = el("input");
        save.type = "checkbox";
        save.checked = w.save;
        save.onchange = () => (w.save = save.checked);
        label.append(save, " Save to startup");
        actions.append(apply, label);
      }
    }
  }
  const close = el("button", "Close");
  close.onclick = () => {
    wifi = null;
    markPath();
    renderPanel();
  };
  actions.append(close);
  box.append(actions);
  return box;
}

// addr is the address change the user is looking at, or null.
interface AddrDraft {
  req: api.AddressRequest;
  plan?: api.AddressPlan;
  done?: string;
  save: boolean;
  confirm: boolean;
  busy?: boolean;
  error?: string;
}
let addr: AddrDraft | null = null;

// previewAddress asks what a change means. Nothing is written until
// the user applies it.
async function previewAddress(req: api.AddressRequest) {
  addr = { req, save: false, confirm: false, busy: true };
  renderPanel();
  try {
    addr.plan = await api.planAddress(req);
  } catch (e) {
    addr.error = e instanceof Error ? e.message : String(e);
  }
  addr.busy = false;
  renderPanel();
}

function renderAddr() {
  const a = addr!;
  const box = el("div");
  box.id = "addrbox";
  box.append(el("h2", a.req.remove ? "Remove address" : "Add address"));
  const close = el("button", "Close");
  close.onclick = () => {
    addr = null;
    renderPanel();
  };
  if (a.busy) box.append(el("p", "Working…", "hint"));
  if (a.error) box.append(el("p", a.error, "error"));
  const row = el("div", undefined, "row");

  if (a.done) {
    box.append(el("p", a.done));
  } else if (a.plan) {
    const p = a.plan;
    box.append(el("h3", p.label));
    if (p.error) box.append(el("p", p.error, "error"));
    else if (p.changes.length === 0) box.append(el("p", "Nothing to change, the address is there already.", "hint"));
    else {
      const ul = el("ul");
      for (const c of p.changes) ul.append(el("li", c));
      box.append(ul);
    }
    for (const w of p.warnings ?? []) box.append(el("p", w, "warn"));

    if (!p.error && p.changes.length > 0) {
      const apply = el("button", "Apply");
      const ready = () => !a.busy && (!p.dangerous || a.confirm);
      apply.disabled = !ready();
      apply.onclick = async () => {
        a.busy = true;
        a.error = undefined;
        renderPanel();
        try {
          const r = await api.applyAddress(a.req, a.save, a.confirm);
          a.done = `${p.changes.join(", ")} on ${p.label}: done` + (r.saved ? ", saved to startup." : ".");
          if (r.saveError) a.error = `Not saved to startup: ${r.saveError}`;
          render(await api.getTopology());
        } catch (e) {
          a.error = e instanceof Error ? e.message : String(e);
        }
        a.busy = false;
        renderPanel();
      };
      const check = (text: string, get: () => boolean, set: (v: boolean) => void) => {
        const label = el("label");
        const box = el("input");
        box.type = "checkbox";
        box.checked = get();
        box.onchange = () => {
          set(box.checked);
          apply.disabled = !ready();
        };
        label.append(box, " " + text);
        return label;
      };
      if (p.dangerous) box.append(check("I understand that this cuts the tool off from the device", () => a.confirm, (v) => (a.confirm = v)));
      row.append(apply, check("Save to startup", () => a.save, (v) => (a.save = v)));
    }
  }
  row.append(close);
  box.append(row);
  return box;
}

// unused is the list of ports without link that the user is looking
// at, or null when that box is closed.
interface UnusedDraft {
  list?: api.PortList[];
  results?: api.PortResult[];
  save: boolean;
  busy?: boolean;
  error?: string;
}
let unused: UnusedDraft | null = null;

async function unusedCall(fn: () => Promise<void>) {
  if (!unused) return;
  unused.busy = true;
  unused.error = undefined;
  renderPanel();
  try {
    await fn();
  } catch (e) {
    if (unused) unused.error = e instanceof Error ? e.message : String(e);
  }
  if (unused) unused.busy = false;
  renderPanel();
}

const findUnused = () =>
  unusedCall(async () => {
    unused!.results = undefined;
    unused!.list = (await api.unusedPorts()).devices;
  });

function renderUnused() {
  const u = unused!;
  const box = el("div");
  box.id = "unusedbox";
  box.append(el("h2", "Disable unused ports"));
  const close = el("button", "Close");
  close.onclick = () => {
    unused = null;
    renderPanel();
  };
  if (u.error) box.append(el("p", u.error, "error"));
  if (u.busy) box.append(el("p", "Working…", "hint"));

  if (u.results) {
    const n = u.results.reduce((sum, r) => sum + r.disabled.length, 0);
    box.append(el("p", `${n} ${n === 1 ? "port" : "ports"} switched off.`));
    const table = el("table");
    for (const r of u.results) {
      const tr = el("tr");
      const what = el("td", r.disabled.join(" ") + (r.saved ? " (saved)" : ""));
      if (r.error) what.append(el("div", r.error, "error"));
      if (r.saveError) what.append(el("div", `Not saved to startup: ${r.saveError}`, "error"));
      if (r.skipped?.length) what.append(el("div", `Left alone, link came up: ${r.skipped.join(" ")}`, "warn"));
      tr.append(el("td", r.label), what);
      table.append(tr);
    }
    const again = el("button", "Look again");
    again.onclick = findUnused;
    const row = el("div", undefined, "row");
    row.append(again, close);
    box.append(table, row);
    return box;
  }

  const row = el("div", undefined, "row");
  if (u.list) {
    const n = u.list.reduce((sum, d) => sum + d.ports.length, 0);
    if (n === 0) {
      box.append(el("p", "No port that is switched on has a link alarm. There is nothing to disable.", "hint"));
    } else {
      box.append(el("p", "These ports are switched on and have a link alarm. A switched off port stays dark when something is plugged in, until it is enabled again on the device. A port whose alarm is shelved is left on.", "hint"));
      const table = el("table");
      for (const d of u.list) {
        const tr = el("tr");
        tr.append(el("td", d.label), el("td", d.ports.join(" ")));
        table.append(tr);
      }
      box.append(table);
      const apply = el("button", `Disable ${n} ${n === 1 ? "port" : "ports"} on ${u.list.length} ${u.list.length === 1 ? "device" : "devices"}`);
      apply.disabled = !!u.busy;
      apply.onclick = () =>
        unusedCall(async () => {
          const ports = Object.fromEntries(u.list!.map((d) => [d.id, d.ports]));
          u.results = (await api.disablePorts(ports, u.save)).results;
          render(await api.getTopology());
        });
      const label = el("label");
      const save = el("input");
      save.type = "checkbox";
      save.checked = u.save;
      save.onchange = () => (u.save = save.checked);
      label.append(save, " Save to startup");
      row.append(apply, label);
    }
  }
  row.append(close);
  box.append(row);
  return box;
}
$("#unused").addEventListener("click", () => {
  unused = { save: false };
  findUnused();
});

// The upgrade box is built once and kept, because a file picked in it
// would be lost if the panel rebuilt it. Only the progress part is
// redrawn.
let upgradeBox: HTMLElement | null = null;
let upgradeJob: api.Upgrade = { state: "idle", devices: [] };
let upgradeTimer: number | undefined;

const upgradeRunning = () => !["idle", "done", "failed", "cancelled"].includes(upgradeJob.state);

// softwareTypes is the device types that can be upgraded, with the
// devices of each.
function softwareTypes() {
  const out = new Map<string, api.Node[]>();
  for (const n of topo.nodes) {
    const t = n.info?.software?.compatible;
    if (!n.managed || !t) continue;
    out.set(t, [...(out.get(t) ?? []), n]);
  }
  return out;
}

function openUpgrade() {
  const box = el("div");
  box.id = "upgradebox";
  box.className = "filebox";
  box.append(el("h2", "Upgrade"));

  const form = el("form");
  const type = el("select");
  type.name = "type";
  const canary = el("select");
  canary.name = "canary";
  const file = el("input");
  file.type = "file";
  file.name = "file";
  file.required = true;
  // The software comes as a .pkg bundle, so the file picker offers those
  // first. It is only a hint. A bundle can have been given another name,
  // and the device is the one to say whether a file is good.
  file.accept = ".pkg";

  const types = softwareTypes();
  for (const [t, nodes] of types) {
    const o = el("option", `${t} (${nodes.length} ${nodes.length === 1 ? "device" : "devices"})`);
    o.value = t;
    type.append(o);
  }
  const fillCanary = () => {
    canary.replaceChildren();
    const none = el("option", "No canary, upgrade all at once");
    none.value = "";
    canary.append(none);
    for (const n of types.get(type.value) ?? []) {
      const o = el("option", n.label + (n.info?.software?.version ? ` (runs ${n.info.software.version})` : ""));
      o.value = n.id;
      canary.append(o);
    }
    // Default to a canary. The first device is as good a pick as any.
    if (canary.options.length > 2) canary.selectedIndex = 1;
  };
  type.onchange = fillCanary;
  fillCanary();

  const wrap = (text: string, input: HTMLElement) => {
    const l = el("label", text);
    l.append(input);
    return l;
  };
  // How many devices get the file at the same time. They share the way
  // to this machine, and on a slow one fewer at a time is quicker.
  const parallel = el("select");
  parallel.name = "parallel";
  for (const n of [1, 2, 4, 8]) {
    const o = el("option", n === 1 ? "One device at a time" : `${n} devices at a time`);
    o.value = String(n);
    o.selected = n === 4;
    parallel.append(o);
  }
  const start = el("button", "Upload and upgrade");
  const close = el("button", "Close");
  close.type = "button";
  close.onclick = () => {
    upgradeBox = null;
    renderPanel();
  };
  const row = el("div", undefined, "row");
  row.append(start, close);
  const note = el("p", "The canary is upgraded and restarted first. The others are only touched if it comes back on the new software. They then all install, and restart once every one of them has, the ones furthest from this machine first so that none is cut off before it has been told.", "hint");
  const error = el("p", undefined, "error");
  form.append(wrap("Type of device", type), wrap("Software file", file), wrap("Canary", canary), wrap("Send the file to", parallel), note, row, error);
  form.onsubmit = async (e) => {
    e.preventDefault();
    const nodes = types.get(type.value) ?? [];
    const who = canary.value ? `${nodes.length} devices, ${nodeLabel(canary.value)} first` : `all ${nodes.length} devices at once, with no canary`;
    if (!(await ask(`Install ${file.files?.[0]?.name} on ${who}? Each device restarts.`, "Install"))) return;
    error.textContent = "";
    start.disabled = true;
    start.textContent = "Uploading…";
    try {
      upgradeJob = await api.startUpgrade(new FormData(form));
      watchUpgrade();
    } catch (err) {
      error.textContent = err instanceof Error ? err.message : String(err);
    }
    start.textContent = "Upload and upgrade";
    drawUpgrade();
  };
  if (types.size === 0) form.replaceChildren(el("p", "No device reports what software it takes, so there is nothing to upgrade.", "hint"), row);

  const progress = el("div");
  progress.id = "upgrade-progress";
  box.append(form, progress);
  upgradeBox = box;
  renderPanel();
  api.getUpgrade().then((u) => {
    upgradeJob = u;
    drawUpgrade();
    if (upgradeRunning()) watchUpgrade();
  }, showError);
}

// watchUpgrade follows a running upgrade until it ends, then reads the
// network again, since the devices run something else now.
function watchUpgrade() {
  clearInterval(upgradeTimer);
  upgradeTimer = setInterval(async () => {
    try {
      upgradeJob = await api.getUpgrade();
    } catch {
      return; // the next round may do better
    }
    drawUpgrade();
    if (!upgradeRunning()) {
      clearInterval(upgradeTimer);
      run(api.getTopology);
    }
  }, 1500);
}

function drawUpgrade() {
  if (!upgradeBox) return;
  const running = upgradeRunning();
  upgradeBox.querySelectorAll<HTMLButtonElement | HTMLSelectElement | HTMLInputElement>("form button[type=submit], form button:not([type]), form select, form input").forEach((x) => (x.disabled = running));
  const out = upgradeBox.querySelector("#upgrade-progress")!;
  out.replaceChildren();
  const u = upgradeJob;
  if (u.state === "idle") return;

  const title: Record<string, string> = {
    canary: "Upgrading the canary",
    installing: "Installing",
    restarting: "Restarting",
    done: "Upgrade done",
    failed: "Upgrade failed",
    cancelled: "Upgrade cancelled",
  };
  out.append(el("h3", `${title[u.state] ?? u.state}: ${u.file}${u.version ? ` (${u.version})` : ""} on ${u.type}`));
  if (u.error) out.append(el("p", u.error, u.state === "cancelled" ? "hint" : "error"));
  // Until the devices restart, none of them has changed what it runs,
  // and the upgrade can be called off.
  if (running && u.state !== "restarting") {
    const cancel = el("button", "Cancel the upgrade");
    cancel.type = "button";
    cancel.onclick = async () => {
      if (!(await ask("Cancel the upgrade? No device has restarted yet. What a device has installed is taken out of its boot order again.", "Cancel the upgrade"))) return;
      cancel.disabled = true;
      try {
        upgradeJob = await api.cancelUpgrade();
      } catch (err) {
        showError(err);
      }
      drawUpgrade();
    };
    out.append(cancel);
  }
  const table = el("table");
  for (const d of u.devices) {
    const tr = el("tr");
    const what = el("td");
    what.append(el("span", d.state + (d.state === "installing" && d.percent ? ` ${d.percent}%` : ""), `state-${d.state}`));
    if (d.state === "installing") {
      const bar = el("progress");
      bar.max = 100;
      bar.value = d.percent ?? 0;
      what.append(bar);
    }
    const detail = d.error ?? (d.state === "done" ? [d.from, d.to].filter(Boolean).join(" to ") : d.message);
    if (detail) what.append(el("div", detail, d.error ? "error" : "hint"));
    tr.append(el("td", d.label + (d.canary ? " (canary)" : "")), what);
    table.append(tr);
  }
  out.append(table);
}
$("#upgrade").addEventListener("click", openUpgrade);

// The restore box is kept like the upgrade box, for the file picked in
// it.
let restoreBox: HTMLElement | null = null;

function openRestore() {
  const box = el("div");
  box.id = "restorebox";
  box.className = "filebox";
  box.append(el("h2", "Restore"));
  const form = el("form");
  const file = el("input");
  file.type = "file";
  file.required = true;
  file.accept = ".zip";
  const l = el("label", "Backup file");
  l.append(file);
  const to = el("select");
  to.append(new Option("Running, takes effect at once", "running"), new Option("Startup, takes effect at a restart", "startup"));
  const tl = el("label", "Restore to");
  tl.append(to);
  const where = () => to.value as "startup" | "running";
  const compare = el("button", "Compare");
  const close = el("button", "Close");
  close.type = "button";
  close.onclick = () => {
    restoreBox = null;
    renderPanel();
  };
  const row = el("div", undefined, "row");
  row.append(compare, close);
  const note = el("p", "The backup is first compared with what the devices have. Nothing is written until you say which devices to restore.", "hint");
  const out = el("div");
  form.append(l, tl, note, row);
  box.append(form, out);
  to.onchange = () => out.replaceChildren();

  const word: Record<api.RestoreResult["status"], string> = {
    differs: "differs from the backup",
    same: "same as the backup",
    missing: "not in the backup",
    restored: "restored",
    failed: "failed",
  };
  const show = (results: api.RestoreResult[], pick: boolean) => {
    out.replaceChildren();
    const table = el("table");
    const boxes: HTMLInputElement[] = [];
    for (const r of results) {
      const tr = el("tr");
      const name = el("td");
      if (pick) {
        const cb = el("input");
        cb.type = "checkbox";
        cb.value = r.id;
        cb.checked = r.status === "differs";
        cb.disabled = r.status !== "differs";
        boxes.push(cb);
        const lab = el("label");
        lab.append(cb, " " + r.label);
        name.append(lab);
      } else name.textContent = r.label;
      const what = el("td");
      what.append(el("span", word[r.status], r.status === "failed" ? "state-failed" : r.status === "restored" ? "state-done" : r.status === "differs" ? "" : "state-skipped"));
      if (r.error) what.append(el("div", r.error, "error"));
      tr.append(name, what);
      table.append(tr);
    }
    out.append(table);
    if (!pick) {
      if (results.some((r) => r.status === "restored"))
        out.append(
          where() === "startup"
            ? el("p", "Only startup was written. The devices go on as they were until they restart. Until then they show as not saved, and Save to startup would write the config they run over what was restored.", "warn")
            : el("p", "Running was written and is in effect. Startup is as it was, so a restart undoes the restore. Use Save to startup to keep it.", "warn"),
        );
      return;
    }
    if (!results.some((r) => r.status === "differs")) {
      out.append(el("p", "No device differs from the backup, so there is nothing to restore.", "hint"));
      return;
    }
    const dst = where();
    const go = el("button", `Restore to ${dst}`);
    go.type = "button";
    go.onclick = async () => {
      const nodes = boxes.filter((b) => b.checked).map((b) => b.value);
      if (nodes.length === 0 || !file.files?.[0]) return;
      const count = `${nodes.length} ${nodes.length === 1 ? "device" : "devices"}`;
      const question =
        dst === "startup"
          ? `Write the config from ${file.files[0].name} to startup on ${count}? It takes effect when a device restarts.`
          : `Write the config from ${file.files[0].name} to running on ${count}? It takes effect at once, the devices furthest away first. A device that is cut off gets back what it had with a restart.`;
      if (!(await ask(question, `Restore to ${dst}`))) return;
      go.disabled = true;
      try {
        const r = await api.restore(file.files[0], dst, nodes);
        show(r.results, false);
        if (r.topology) render(r.topology);
      } catch (err) {
        showError(err);
        go.disabled = false;
      }
    };
    out.append(go);
  };
  form.onsubmit = async (e) => {
    e.preventDefault();
    if (!file.files?.[0]) return;
    compare.disabled = true;
    out.replaceChildren(el("p", `Reading the ${where()} config of every device…`, "hint"));
    try {
      show((await api.restore(file.files[0], where())).results, true);
    } catch (err) {
      out.replaceChildren(el("p", err instanceof Error ? err.message : String(err), "error"));
    }
    compare.disabled = false;
  };
  restoreBox = box;
  renderPanel();
}
$("#restore").addEventListener("click", openRestore);

// closeConsole ends the open console, if there is one.
let closeConsole: (() => void) | null = null;

// openConsole shows a terminal under the map. The server holds the SSH
// session and uses the credentials the device was added with.
function openConsole(node: api.Node) {
  closeConsole?.();
  $("#console").hidden = false;
  $("#console-title").textContent = `Console on ${node.label}`;
  cy.resize();

  const term = new Terminal({ cursorBlink: true, fontSize: 13 });
  const fit = new FitAddon();
  term.loadAddon(fit);
  term.open($("#term"));
  fit.fit();

  const scheme = location.protocol === "https:" ? "wss" : "ws";
  const ws = new WebSocket(api.withKey(`${scheme}://${location.host}/api/console/${encodeURIComponent(node.id)}?cols=${term.cols}&rows=${term.rows}`));
  ws.binaryType = "arraybuffer";
  const enc = new TextEncoder();
  ws.onmessage = (e) => term.write(typeof e.data === "string" ? e.data : new Uint8Array(e.data));
  ws.onerror = () => term.write("\r\nCould not reach the Koll server.\r\n");
  term.onData((d) => {
    if (ws.readyState === WebSocket.OPEN) ws.send(enc.encode(d));
  });
  term.onResize(({ cols, rows }) => {
    if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ cols, rows }));
  });
  const refit = () => fit.fit();
  addEventListener("resize", refit);
  term.focus();

  closeConsole = () => {
    removeEventListener("resize", refit);
    ws.close();
    term.dispose();
    $("#console").hidden = true;
    closeConsole = null;
    cy.resize();
  };
}
$("#console-close").addEventListener("click", () => closeConsole?.());

// The panel grows to fit what is in it, and then stays that wide. A
// panel that shrank back every time a narrower thing was shown would
// move the map with it. The width is remembered between visits. The
// edge can be dragged to set it by hand, which is also how to make it
// narrower again.
let panelWidth = 0;
try {
  panelWidth = Number(localStorage.getItem("panel-width")) || 0;
} catch {
  // No storage, then the width just lasts as long as the page.
}
function setPanelWidth(w: number) {
  panelWidth = Math.round(Math.max(420, Math.min(w, innerWidth * 0.6)));
  $("#panel").style.setProperty("--panel-min", `${panelWidth}px`);
  try {
    localStorage.setItem("panel-width", String(panelWidth));
  } catch {
    // See above.
  }
}
if (panelWidth) setPanelWidth(panelWidth);

function renderPanel() {
  // The map is being brought up to date while the user types in the
  // panel. The panel is drawn when they are done.
  if (holdPanel) {
    panelStale = true;
    return;
  }
  const had = $("#panel").childElementCount > 0;
  drawPanel();
  const w = $("#panel").offsetWidth;
  if (w > panelWidth) setPanelWidth(w);
  // The map makes room for a panel that came or went, while the view
  // is not the user's own.
  if (view === "map" && autoView && had !== $("#panel").childElementCount > 0 && cy.nodes().nonempty()) fitView();
}

$("#grip").addEventListener("pointerdown", (down) => {
  const grip = down.currentTarget as HTMLElement;
  grip.setPointerCapture(down.pointerId);
  grip.classList.add("dragging");
  const move = (e: PointerEvent) => setPanelWidth(innerWidth - e.clientX);
  const up = () => {
    grip.classList.remove("dragging");
    grip.removeEventListener("pointermove", move);
    grip.removeEventListener("pointerup", up);
    // The content may need more than what was asked for.
    const w = $("#panel").offsetWidth;
    if (w > panelWidth) setPanelWidth(w);
  };
  grip.addEventListener("pointermove", move);
  grip.addEventListener("pointerup", up);
  down.preventDefault();
});

function drawPanel() {
  const panel = $("#panel");
  panel.replaceChildren();
  drawViews();
  $("#vlan").hidden = vlan !== null;
  // An SSID needs a device with a wifi radio to be on.
  $("#ssid").hidden = radioNodes().length === 0 && !wifi;
  // What is picked can be put away, and found on the map from a list.
  const title = (text: string, id?: string) => {
    const t = el("div", undefined, "title");
    const h = el("h2", text);
    const side = el("span");
    if (id && view !== "map") {
      const show = el("button", "\u2316");
      show.title = "Show on the map";
      show.onclick = () => goTo(id, true);
      side.append(show);
    }
    const close = el("button", "\u00d7");
    close.title = "Put away";
    close.onclick = () => cy.elements().unselect();
    side.append(close);
    t.append(h, side);
    return t;
  };
  if (net) panel.append(renderNet());
  if (wifi) panel.append(renderWifi());
  if (addr) panel.append(renderAddr());
  if (unused) panel.append(renderUnused());
  if (upgradeBox) panel.append(upgradeBox);
  if (restoreBox) panel.append(restoreBox);
  if (vlan) panel.append(renderVlan());
  const link = topo.links.find((l) => linkKey(l) === selectedLink);
  if (link) {
    renderLink(panel, link);
    const h = panel.querySelector(":scope > h2:last-of-type");
    if (h) h.replaceWith(title(h.textContent ?? ""));
  }
  const node = topo.nodes.find((n) => n.id === selected);
  if (!node) return;

  panel.append(title(node.label, node.id));

  if (!node.managed) {
    const more = (node.addresses ?? []).slice(1);
    const link = topo.links.find((l) => l.a.node === node.id || l.b.node === node.id);
    panel.append(
      facts([
        ["State", node.found === "wifi" ? "A wifi client, not managed" : node.found === "mac" ? "Seen by the switch it is on, not managed" : "Seen through LLDP, not managed"],
        ["MAC address", node.mac],
        ["Found on", node.found && link ? endLabel(link.a.node === node.id ? link.b : link.a) : undefined],
        ["Address", node.address],
        // Tried too when it does not answer on the first.
        ["Also seen on", more.join(", ") || undefined],
      ]),
    );
    const via = link && (link.a.node === node.id ? link.b.node : link.a.node);
    if (node.address && via) {
      const viaLabel = topo.nodes.find((n) => n.id === via)?.label ?? via;
      const btn = el("button", `Add with the credentials of ${viaLabel}`);
      btn.onclick = () => run(() => api.addDevice({ address: node.address!, like: via }));
      panel.append(btn);
    } else {
      panel.append(el("p", node.found ? "No address is known for it." : "It sent no management address. Add it by address with Add device."));
    }
    return;
  }

  const i = node.info;
  panel.append(
    facts([
      ["Address", node.address],
      ["Model", [i?.vendor, i?.model].filter(Boolean).join(" ")],
      ["Serial", i?.serial],
      ["MAC", i?.chassisMac],
      ["Driver", i && `${i.driver} (${i.modules} YANG modules)`],
      // A device that is not followed is as it was when last read.
      ["Changes", i && (topo.followed?.includes(node.id) ? "shown as they happen" : "not followed, the device does not answer on its notification streams. Refresh reads it again.")],
      ["Software", i?.software && [i.software.version, i.software.compatible, i.software.booted && `running from ${i.software.booted}`].filter(Boolean).join(", ")],
    ]),
  );
  if (i) {
    panel.append(el("h3", "IP addresses"));
    const table = el("table", undefined, "wide");
    for (const p of i.interfaces) {
      for (const a of p.addresses ?? []) {
        const tr = el("tr");
        const td = el("td");
        // Only an address that is set in the configuration can be
        // removed. The rest is the device's own doing.
        if (p.configured?.includes(a) && p.name !== "lo") {
          const rm = el("button", "Remove");
          rm.onclick = () => previewAddress({ node: node.id, port: p.name, address: a, remove: true });
          td.append(rm);
        }
        tr.append(el("td", p.name), el("td", a), td);
        table.append(tr);
      }
    }
    if (table.children.length) panel.append(table);

    // A bridge port cannot have an address, so it is not offered.
    const form = el("form", undefined, "addrform");
    const port = el("select");
    for (const p of i.interfaces) {
      if (p.bridge) continue;
      const o = el("option", p.name);
      o.value = p.name;
      port.append(o);
    }
    const input = el("input");
    input.placeholder = "Address, 10.0.0.5/24";
    input.required = true;
    form.append(port, input, el("button", "Add"));
    form.onsubmit = (e) => {
      e.preventDefault();
      previewAddress({ node: node.id, port: port.value, address: input.value.trim(), remove: false });
    };
    panel.append(form);
  }
  if (node.error) panel.append(el("p", node.error, "error"));
  if (topo.locked.includes(node.id)) {
    const btn = el("button", "Log in");
    btn.onclick = () => openLogin();
    panel.append(btn);
  }
  if (i?.alarms?.length) {
    panel.append(el("h3", `Alarms (${i.alarms.length})`));
    const table = el("table");
    for (const a of i.alarms) {
      const tr = el("tr");
      const since = a.since ? new Date(a.since) : null;
      tr.append(
        el("td", a.severity, `sev-${a.severity}`),
        el("td", a.text || `${a.type}${a.resource ? " on " + a.resource : ""}`),
        el("td", since && !isNaN(since.getTime()) ? since.toLocaleString() : "", "hint"),
      );
      table.append(tr);
    }
    panel.append(table);
  }
  if (i?.config === "unsaved") {
    panel.append(el("p", "The running config is not saved to startup. What differs is lost when the device restarts.", "warn"));
    const btn = el("button", "Save to startup");
    btn.onclick = () => save([node]);
    panel.append(btn);
  }

  if (i) {
    const peer = peers(node.id);
    const table = el("table", undefined, "wide");
    const head = el("tr");
    head.append(el("th", "Port"), el("th", "Type"), el("th", "Link"), el("th", "VLANs"), el("th", "Connected to"));
    if (i.hasAlarms) head.append(el("th", "Link alarm"));
    if (vlan) head.append(el("th"));
    table.append(head);
    const alarmed = new Set((i.alarms ?? []).filter((a) => a.type === "link-down").map((a) => a.resource));
    for (const p of i.interfaces) {
      const tr = el("tr");
      tr.append(el("td", p.name), el("td", p.type), el("td", linkText(p), p.operStatus === "up" ? "up" : "down"), el("td", (p.vlans ?? []).map((v) => v.vid + (v.tagged ? "t" : "u")).join(" ")), el("td", peer.get(p.name) ?? ""));
      if (i.hasAlarms) {
        // A shelved port stays on and says nothing when it has no
        // link. It can be taken back whether it has link or not, and
        // shelved before the cable is pulled.
        const td = el("td");
        if (p.type === "ethernet") {
          const btn = el("button", p.shelved ? "Unshelve" : "Shelve");
          btn.title = p.shelved ? "Show the alarm again when this port has no link" : "Keep the port on, and do not alarm when it has no link";
          btn.onclick = () => run(() => api.shelvePorts(node.id, [p.name], !p.shelved));
          td.append(btn);
          if (p.shelved) td.append(el("span", " shelved", "hint"));
        }
        tr.append(td);
      }
      if (vlan) {
        const td = el("td");
        // Any port can be an end, also one with a neighbor, since the
        // neighbor may be a host. The server refuses a port that the
        // path itself has to use.
        if (p.type !== "loopback" && p.type !== "bridge") {
          const picked = [vlan.a, vlan.b].some((e) => e?.node === node.id && e.port === p.name);
          const btn = el("button", picked ? "Picked" : "Pick");
          btn.disabled = picked;
          btn.onclick = () => pick({ node: node.id, port: p.name });
          td.append(btn);
        }
        tr.append(td);
      }
      table.append(tr);
    }
    panel.append(table);
    const loud = i.interfaces.filter((p) => p.type === "ethernet" && alarmed.has(p.name)).map((p) => p.name);
    if (i.hasAlarms && loud.length > 1) {
      const all = el("button", `Shelve the ${loud.length} ports with a link alarm`);
      all.onclick = () => run(() => api.shelvePorts(node.id, loud, true));
      panel.append(all, " ");
    }
  }

  const con = el("button", "Console");
  con.onclick = () => openConsole(node);
  panel.append(con, " ");

  const rm = el("button", "Remove from project");
  rm.onclick = () => run(() => api.removeDevice(node.id));
  panel.append(rm);
}

const unsavedNodes = () => topo.nodes.filter((n) => n.info?.config === "unsaved");

// toast says something at the bottom of the page for a while. A click
// puts it away.
function toast(text: string, error = false) {
  const t = el("div", text, "toast" + (error ? " error" : ""));
  const gone = () => {
    t.classList.add("out");
    setTimeout(() => t.remove(), 250);
  };
  t.onclick = gone;
  setTimeout(gone, error ? 12000 : 5000);
  const box = $("#toasts");
  box.append(t);
  while (box.children.length > 4) box.firstElementChild!.remove();
}

// busy says in the top bar that something is under way, until it is
// called with nothing.
function busy(text?: string) {
  const b = $("#busy");
  b.hidden = !text;
  b.textContent = text ?? "";
}

// showStatus draws the counts in the corner of the view: how many devices, how
// many alarms, and how many devices that need something done. A count
// leads to where that is. A note is said beside it.
function showStatus(note?: string) {
  const chip = (name: string, text: string, colour: string, go: () => void) => {
    const c = el("button", "", "chip");
    c.append(el("small", name), text);
    if (colour) c.style.setProperty("--c", colour);
    c.onclick = go;
    return c;
  };
  const out: HTMLElement[] = [];
  const managed = topo.nodes.filter((n) => n.managed).length;
  if (managed) out.push(chip("Devices", String(managed), "", () => setView("devices")));
  const alarmed = alarmNodes();
  const alarms = alarmed.reduce((sum, n) => sum + n.info!.alarms!.length, 0);
  if (alarms) {
    const worst = alarmed.map((n) => n.info!.alarms![0].severity).sort((a, b) => sevRank(a) - sevRank(b))[0];
    out.push(chip("Alarms", String(alarms), `var(--sev-${sevRank(worst) < 4 ? worst : "indeterminate"})`, () => setView("alarms")));
  }
  const unsaved = unsavedNodes().length;
  if (unsaved) {
    const c = chip("Not saved", String(unsaved), "var(--warn)", () => save(unsavedNodes()));
    c.title = "Running config that is not in startup, and is lost at a restart. Press to save.";
    out.push(c);
  }
  if (topo.locked.length) out.push(chip("Not logged in", String(topo.locked.length), "var(--warn)", () => openLogin()));
  if (topo.neighbors?.length) out.push(chip("Neighbors", String(topo.neighbors.length), "", () => offerNeighbors(true)));
  const bad = topo.nodes.filter((n) => n.error && !topo.locked.includes(n.id)).length;
  if (bad) {
    out.push(
      chip("Unreachable", String(bad), "var(--bad)", () => {
        devSort = { key: "State", up: false };
        setView("devices");
      }),
    );
  }
  $("#chips").replaceChildren(...out);
  if (note) toast(note);
}

// save copies running to startup on some devices, after asking.
async function save(nodes: api.Node[]) {
  if (nodes.length === 0) {
    showStatus("Nothing to save, every device has its running config in startup.");
    return;
  }
  const names = nodes.map((n) => n.label).join(", ");
  if (!(await ask(`Save the running config to startup on ${nodes.length === 1 ? names : `${nodes.length} devices: ${names}`}?`, "Save"))) return;
  busy("Saving…");
  try {
    const r = await api.saveConfig(nodes.map((n) => n.id));
    render(r.topology);
    const failed = r.results.filter((x) => x.error);
    if (failed.length) {
      showStatus();
      showError(`Not saved on ${failed.map((x) => `${x.label} (${x.error})`).join(", ")}`);
    } else {
      showStatus(`Saved on ${r.results.length} ${r.results.length === 1 ? "device" : "devices"}.`);
    }
  } catch (e) {
    showError(e);
  } finally {
    busy();
  }
}
$("#save").addEventListener("click", () => save(unsavedNodes()));

function showError(e: unknown) {
  toast(e instanceof Error ? e.message : String(e), true);
}

// ask puts a question that is answered with yes or no.
function ask(text: string, yes = "OK"): Promise<boolean> {
  const box = $<HTMLDialogElement>("#ask-box");
  $("#ask-text").textContent = text;
  $("#ask-yes").textContent = yes;
  box.returnValue = "no";
  box.showModal();
  return new Promise((done) => box.addEventListener("close", () => done(box.returnValue === "yes"), { once: true }));
}

// run performs one API call that returns the new topology, with the
// buttons disabled while it is in flight.
async function run(fn: () => Promise<api.Topology>) {
  // Each button gets back the state it had. One that was off for a
  // reason of its own, such as the upgrade form while an upgrade runs,
  // must not come back on. Buttons that the redraw makes are new and
  // are left as they were made.
  const buttons = [...document.querySelectorAll<HTMLButtonElement>("button")];
  const was = buttons.map((b) => b.disabled);
  buttons.forEach((b) => (b.disabled = true));
  busy("Working…");
  working++;
  try {
    render(await fn());
  } catch (e) {
    showError(e);
  } finally {
    working--;
    if (working === 0) busy();
    buttons.forEach((b, i) => (b.disabled = was[i]));
  }
}

// The buttons on the map.
const zoomBy = (f: number) => {
  autoView = false;
  cy.animate({ zoom: { level: cy.zoom() * f, renderedPosition: { x: cy.width() / 2, y: cy.height() / 2 } } }, { duration: 150 });
};
$("#zoom-in").addEventListener("click", () => zoomBy(1.35));
$("#zoom-out").addEventListener("click", () => zoomBy(1 / 1.35));
$("#zoom-fit").addEventListener("click", fitView);

$("#theme").addEventListener("click", () => {
  const dark = matchMedia("(prefers-color-scheme: dark)").matches;
  // The first press goes away from what the system has. The next goes
  // back to following it.
  theme = theme ? "" : dark ? "light" : "dark";
  if (theme) document.documentElement.dataset.theme = theme;
  else delete document.documentElement.dataset.theme;
  try {
    localStorage.setItem("theme", theme);
  } catch {
    // Then it lasts as long as the page.
  }
  applyStyle();
});

// Find a device by what is known of it: name, addresses, MAC, model.
// Enter goes to the first hit.
let hitAt = 0;
function hits() {
  const words = $<HTMLInputElement>("#search").value.trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (words.length === 0) return [];
  return topo.nodes
    .filter((n) => {
      const i = n.info;
      const hay = [n.label, n.address, ...(n.addresses ?? []), n.mac, i?.chassisMac, i?.serial, i?.model, ...(i?.interfaces.flatMap((p) => p.addresses ?? []) ?? [])].filter(Boolean).join(" ").toLowerCase();
      return words.every((w) => hay.includes(w));
    })
    .slice(0, 8);
}
function drawHits() {
  const box = $("#hits");
  const found = hits();
  const empty = $<HTMLInputElement>("#search").value.trim() === "";
  box.hidden = empty;
  if (empty) return;
  hitAt = Math.min(hitAt, Math.max(found.length - 1, 0));
  box.replaceChildren(
    ...found.map((n, i) => {
      const b = el("button", undefined, i === hitAt ? "at" : "");
      b.type = "button";
      b.append(el("span", n.label), el("small", n.address ?? (n.managed ? "" : "not managed")));
      // Before the field loses the focus, which closes the list.
      b.onmousedown = (e) => {
        e.preventDefault();
        pickHit(n);
      };
      return b;
    }),
  );
  if (found.length === 0) box.append(el("p", "Nothing found."));
}
function pickHit(n: api.Node) {
  const s = $<HTMLInputElement>("#search");
  s.value = "";
  s.blur();
  $("#hits").hidden = true;
  // What is looked for is shown, whatever was taken off the map.
  if (!onMap(n)) {
    if (wanted && !wanted(n)) setOnly("");
    if (!others) setOthers(true);
  }
  goTo(n.id, true);
}
$("#search").addEventListener("input", () => {
  hitAt = 0;
  drawHits();
});
$("#search").addEventListener("focus", drawHits);
$("#search").addEventListener("blur", () => ($("#hits").hidden = true));
$("#search").addEventListener("keydown", (e) => {
  const found = hits();
  if (e.key === "ArrowDown" || e.key === "ArrowUp") {
    hitAt = (hitAt + (e.key === "ArrowDown" ? 1 : found.length - 1)) % Math.max(found.length, 1);
    drawHits();
    e.preventDefault();
  } else if (e.key === "Enter" && found[hitAt]) {
    pickHit(found[hitAt]);
  } else if (e.key === "Escape") {
    (e.target as HTMLInputElement).value = "";
    (e.target as HTMLInputElement).blur();
  }
});

// A few keys, for when nothing is being typed.
document.addEventListener("keydown", (e) => {
  if (e.ctrlKey || e.metaKey || e.altKey || document.querySelector("dialog[open]")) return;
  if ((e.target as HTMLElement).closest?.("input, textarea, select, #term")) return;
  const views: Record<string, View> = { "1": "map", "2": "devices", "3": "alarms", "4": "networks" };
  if (e.key === "/") $<HTMLInputElement>("#search").focus();
  else if (e.key === "r") run(api.refresh);
  else if (e.key === "a") openAdd();
  else if (views[e.key]) setView(views[e.key]);
  else if (e.key === "Escape") cy.elements().unselect();
  else return;
  e.preventDefault();
});

function openAdd() {
  const box = $<HTMLDialogElement>("#add-box");
  $("#add-error").textContent = "";
  if (!box.open) box.showModal();
  $<HTMLInputElement>("#add input[name=address]").focus();
}
$("#add-open").addEventListener("click", openAdd);
$("#empty-add").addEventListener("click", openAdd);
$("#add-cancel").addEventListener("click", () => $<HTMLDialogElement>("#add-box").close());
$<HTMLFormElement>("#add").addEventListener("submit", async (e) => {
  e.preventDefault();
  const form = e.target as HTMLFormElement;
  const f = new FormData(form);
  const failed = $("#add-error");
  failed.textContent = "";
  let error: unknown;
  await run(() =>
    api
      .addDevice({
        address: String(f.get("address")),
        username: String(f.get("username")),
        password: String(f.get("password")),
      })
      .catch((err) => {
        error = err;
        throw err;
      }),
  );
  if (error) {
    failed.textContent = error instanceof Error ? error.message : String(error);
    return;
  }
  (form.elements.namedItem("address") as HTMLInputElement).value = "";
  (form.elements.namedItem("password") as HTMLInputElement).value = "";
  $<HTMLDialogElement>("#add-box").close();
  offerNeighbors();
});

// A neighbor that is not managed says itself what it is called and
// where it is reached. The login is sent there when it is tried, so
// that is asked about first: once for each neighbor, and again from
// the count of them in the corner.
const offered = new Set<string>();
function offerNeighbors(again = false) {
  const box = $<HTMLDialogElement>("#neighbors-box");
  const list = (topo.neighbors ?? []).filter((n) => again || !offered.has(n.id));
  if (list.length === 0 || box.open) return;
  const rows = list.map((n) => {
    offered.add(n.id);
    const l = el("label", "", "tick");
    const t = el("input");
    t.type = "checkbox";
    t.name = "node";
    t.value = n.id;
    t.checked = true;
    l.append(t, n.label, el("small", `${n.address}, on ${n.via}`));
    return l;
  });
  $("#neighbors-list").replaceChildren(...rows);
  $<HTMLFormElement>("#neighbors-form").reset();
  rows.forEach((l) => (l.querySelector("input")!.checked = true));
  box.showModal();
}
$("#neighbors-later").addEventListener("click", () => $<HTMLDialogElement>("#neighbors-box").close());
$<HTMLFormElement>("#neighbors-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = new FormData(e.target as HTMLFormElement);
  const nodes = f.getAll("node").map(String);
  $<HTMLDialogElement>("#neighbors-box").close();
  if (nodes.length === 0) return;
  let added = -1;
  await run(async () => {
    const r = await api.tryNeighbors(nodes, f.get("deep") !== null);
    added = r.added;
    return r.topology;
  });
  if (added < 0) return;
  toast(added === nodes.length ? `Added ${added === 1 ? "it" : `all ${added}`}.` : `${added} of ${nodes.length} took the login. The others can be added with a login of their own.`, added < nodes.length);
  // Those behind the ones that were added.
  offerNeighbors();
});

// Without the key the server answers nothing. The key is in the
// address Koll gives when it starts.
api.whenLocked(() => {
  const box = $<HTMLDialogElement>("#key-box");
  if (!box.open) box.showModal();
});
$("#key-box").addEventListener("cancel", (e) => e.preventDefault());
$<HTMLFormElement>("#key-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const text = String(new FormData(e.target as HTMLFormElement).get("key")).trim();
  api.setKey(/key=([0-9a-f]+)/.exec(text)?.[1] ?? text);
  location.reload();
});

// Logins are not kept anywhere but in the running server, so a server
// that has just been started has none. The window asks for one and it
// is tried on every device that needs it. It comes up by itself until
// the user has said Later, after that from the button in the top bar.
let loginLater = false;
// The project password comes before that: it opens the logins that are
// saved, and what is left to ask for is the devices it has none for.
let unlockLater = false;
function lockedLabels() {
  return topo.nodes.filter((n) => topo.locked.includes(n.id)).map((n) => n.label);
}
// Before anything else, which project. It is asked once, when Koll is
// started as a program on the desktop without being told. The last
// line of the list is a new project, which is given a name.
const newProject = "\u0000new";
function chooseKind() {
  const fresh = $<HTMLSelectElement>("#choose-list").value === newProject;
  $("#choose-new").hidden = !fresh;
  $("#choose-open").textContent = fresh ? "Create" : "Open";
  if (fresh) $<HTMLInputElement>("#choose-new input").focus();
}
async function chooseProject() {
  const box = $<HTMLDialogElement>("#choose-box");
  if (box.open) return;
  $("#choose-error").textContent = "";
  const list = $<HTMLSelectElement>("#choose-list");
  list.replaceChildren(new Option("New project…", newProject));
  box.showModal();
  chooseKind();
  try {
    const { projects } = await api.listProjects();
    list.prepend(
      ...projects.map((p) => {
        const what = [`${p.devices} ${p.devices === 1 ? "device" : "devices"}`, p.protected ? "password" : ""].filter(Boolean).join(", ");
        return new Option(`${p.name} (${what})`, p.name);
      }),
    );
    list.selectedIndex = 0;
    chooseKind();
    if (projects.length > 0) list.focus();
  } catch (e) {
    $("#choose-error").textContent = e instanceof Error ? e.message : String(e);
  }
}
async function openProject(name: string, create: boolean) {
  let error: unknown;
  await run(() => api.openProject(name, create).catch((err) => { error = err; throw err; }));
  if (error) $("#choose-error").textContent = error instanceof Error ? error.message : String(error);
}
// There is nothing behind the question to go back to.
$("#choose-box").addEventListener("cancel", (e) => e.preventDefault());
$("#choose-list").addEventListener("change", chooseKind);
$<HTMLFormElement>("#choose-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const picked = $<HTMLSelectElement>("#choose-list").value;
  if (picked !== newProject) return void openProject(picked, false);
  const name = $<HTMLInputElement>("#choose-new input").value.trim();
  if (name === "") $("#choose-error").textContent = "Give the new project a name.";
  else openProject(name, true);
});

function askLogin() {
  const box = $<HTMLDialogElement>("#login-box");
  const p = topo.project;
  const choose = $<HTMLDialogElement>("#choose-box");
  if (p.choose) {
    chooseProject();
    return;
  }
  if (choose.open) choose.close();
  $("#project").textContent = p.name + (p.sealed ? " (locked)" : "");
  $("#version").textContent = topo.version ? `Koll ${topo.version}` : "";
  $<HTMLButtonElement>("#projpass").disabled = p.name === "";
  const unlock = $<HTMLDialogElement>("#unlock-box");
  if (p.sealed && !unlockLater) {
    if (!unlock.open) {
      $("#unlock-error").textContent = "";
      unlock.showModal();
    }
    return;
  }
  if (!p.sealed && unlock.open) unlock.close();
  const names = lockedLabels();
  const btn = $<HTMLButtonElement>("#login");
  btn.hidden = names.length === 0;
  btn.textContent = `Log in (${names.length})`;
  if (names.length === 0) {
    loginLater = false;
    if (box.open) box.close();
    return;
  }
  // Right after a start it is all of them, and their names say nothing.
  const all = names.length === topo.nodes.filter((n) => n.managed).length;
  $("#login-what").textContent =
    (names.length === 1 ? `${names[0]} needs a login.` : all ? `The ${names.length} devices need a login.` : `${names.length} devices need a login: ${names.join(", ")}.`) +
    (names.length === 1 ? " It" : " It is tried on all of them, and") +
    (p.protected && !p.sealed ? " is saved in the project file, encrypted." : " is kept until Koll is stopped.");
  if (!box.open && !loginLater) openLogin();
}
function openLogin() {
  const box = $<HTMLDialogElement>("#login-box");
  $("#login-error").textContent = "";
  if (!box.open) box.showModal();
  $<HTMLInputElement>("#login-form input[name=password]").focus();
}
$("#login").addEventListener("click", openLogin);
$("#login-later").addEventListener("click", () => $<HTMLDialogElement>("#login-box").close());
// Also when it is closed with Escape.
$("#login-box").addEventListener("close", () => (loginLater = topo.locked.length > 0));
$<HTMLFormElement>("#login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const form = e.target as HTMLFormElement;
  const f = new FormData(form);
  const pass = form.elements.namedItem("password") as HTMLInputElement;
  const before = topo.locked.length;
  const failed = $("#login-error");
  failed.textContent = "";
  let error: unknown;
  await run(() => api.login(String(f.get("username")), String(f.get("password"))).catch((err) => { error = err; throw err; }));
  pass.value = "";
  if (error) failed.textContent = error instanceof Error ? error.message : String(error);
  else if (topo.locked.length === before) failed.textContent = before === 1 ? "The device did not take that login." : "No device took that login.";
  else if (topo.locked.length) failed.textContent = `Not taken by ${lockedLabels().join(", ")}. Try another login for ${topo.locked.length === 1 ? "it" : "them"}.`;
  if (!error && topo.locked.length < before) offerNeighbors();
});

$("#unlock-later").addEventListener("click", () => $<HTMLDialogElement>("#unlock-box").close());
$("#unlock-box").addEventListener("close", () => {
  unlockLater = topo.project.sealed;
  askLogin();
});
$<HTMLFormElement>("#unlock-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const pass = (e.target as HTMLFormElement).elements.namedItem("password") as HTMLInputElement;
  const failed = $("#unlock-error");
  failed.textContent = "";
  let error: unknown;
  await run(() => api.unlockProject(pass.value).catch((err) => { error = err; throw err; }));
  pass.value = "";
  if (error) failed.textContent = error instanceof Error ? error.message : String(error);
  // The devices are read after the answer, and show as they have been.
  else toast("The project is open. Reading the devices…");
});

$("#projpass").addEventListener("click", () => {
  const p = topo.project;
  const form = $<HTMLFormElement>("#pass-form");
  form.reset();
  $("#pass-error").textContent = "";
  $("#pass-what").textContent = p.sealed
    ? "The project has a password that has not been given. A new one replaces it, and the logins that are saved under the old one are lost."
    : p.protected
      ? "The logins of the devices are saved in the project file, encrypted with the project password."
      : "With a password, the logins of the devices are saved in the project file, encrypted with it. Koll then asks for this password when it is started, in place of the logins.";
  $<HTMLButtonElement>("#pass-remove").hidden = !p.protected;
  $<HTMLDialogElement>("#pass-box").showModal();
});
$("#pass-cancel").addEventListener("click", () => $<HTMLDialogElement>("#pass-box").close());
async function setProjectPassword(password: string) {
  const failed = $("#pass-error");
  let error: unknown;
  await run(() => api.setProjectPassword(password).catch((err) => { error = err; throw err; }));
  if (error) failed.textContent = error instanceof Error ? error.message : String(error);
  else {
    $<HTMLDialogElement>("#pass-box").close();
    showStatus(password ? "The logins are saved in the project file." : "The logins are no longer saved.");
  }
}
$("#pass-remove").addEventListener("click", async () => {
  if (await ask("Remove the project password? The logins are taken out of the project file and are asked for at every start.", "Remove")) setProjectPassword("");
});
$<HTMLFormElement>("#pass-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = new FormData(e.target as HTMLFormElement);
  if (f.get("password") !== f.get("again")) {
    $("#pass-error").textContent = "The two are not the same.";
    return;
  }
  setProjectPassword(String(f.get("password")));
});

$("#refresh").addEventListener("click", () => run(api.refresh));
$("#arrange").addEventListener("click", arrange);
$("#others").addEventListener("click", () => setOthers(!others));
let sieving = 0;
$<HTMLInputElement>("#others-filter").addEventListener("input", (e) => {
  const text = (e.currentTarget as HTMLInputElement).value;
  clearTimeout(sieving);
  sieving = setTimeout(() => setOnly(text), 150);
});
$<HTMLButtonElement>("#backup").addEventListener("click", async (e) => {
  const btn = e.currentTarget as HTMLButtonElement;
  btn.disabled = true;
  busy("Reading the startup config of every device…");
  try {
    const b = await api.backup();
    const a = el("a");
    a.href = URL.createObjectURL(b.zip);
    a.download = b.name;
    a.click();
    URL.revokeObjectURL(a.href);
    const ok = b.devices - b.failed;
    toast(`Backed up ${ok} of ${b.devices} devices to ${b.name}` + (b.failed ? ". The failures are listed in backup.txt in the zip." : ""), b.failed > 0);
  } catch (err) {
    showError(err);
  } finally {
    busy();
    btn.disabled = false;
  }
});
$("#ssid").addEventListener("click", () => {
  wifi ??= { ssid: "", skip: new Set(), bands: null, names: {}, passphrase: "", security: "", roaming: null, steering: true, vid: "", vids: {}, uplinkNode: "", uplinkPort: "", uplinkTagged: true, redundant: false, save: false, confirm: false };
  renderPanel();
});
$("#vlan").addEventListener("click", () => {
  vlan = { vid: "", save: false, shortest: false };
  renderPanel();
});

setView((["devices", "alarms", "networks"] as View[]).find((v) => location.hash === `#${v}`) ?? "map");
run(api.getTopology).then(listen);
