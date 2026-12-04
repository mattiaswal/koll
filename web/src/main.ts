import cytoscape from "cytoscape";
import fcose from "cytoscape-fcose";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import jack from "./jack.png";
import * as api from "./api";

const $ = <T extends HTMLElement>(sel: string) => document.querySelector<T>(sel)!;
const css = (name: string) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();

let topo: api.Topology = { nodes: [], links: [], nets: [], layout: {}, followed: [], locked: [], project: { name: "", protected: false, sealed: false } };
let selectedNet: string | null = null;

// Alarms come worst first from the server.
const severe = (s?: string) => s === "critical" || s === "major";
const alarmNodes = () => topo.nodes.filter((n) => n.info?.alarms?.length);

function alarmClass(n: api.Node) {
  const worst = n.info?.alarms?.[0];
  if (!worst) return "";
  return ["critical", "major", "minor", "warning"].includes(worst.severity) ? `alarm-${worst.severity}` : "alarm-indeterminate";
}

// alarmLabel is the line under a device on the map that says it has
// alarms.
function alarmLabel(n: api.Node) {
  const count = n.info?.alarms?.length ?? 0;
  return count ? [`\u26a0 ${count} ${count === 1 ? "alarm" : "alarms"}`] : [];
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
  live = new EventSource("/api/events");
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
  cy.fit(undefined, 60);
  if (cy.zoom() > 1) cy.zoom({ level: 1, renderedPosition: { x: cy.width() / 2, y: cy.height() / 2 } });
  autoView = true;
}
cy.on("scrollzoom pinchzoom dragpan", () => (autoView = false));
new ResizeObserver(() => {
  if (autoView && cy.nodes().nonempty()) fitView();
  else cy.resize();
}).observe($("#map"));

// For looking at the map from the browser console.
Object.assign(window, { cy, crossings });

function applyStyle() {
  cy.style([
    {
      selector: "node",
      style: {
        shape: "round-rectangle",
        width: 56,
        height: 34,
        label: "data(label)",
        "text-valign": "bottom",
        "text-margin-y": 6,
        "text-wrap": "wrap",
        "line-height": 1.25,
        "font-size": 12,
        color: css("--text"),
        "background-color": css("--surface"),
        "border-width": 2,
        "border-color": css("--ok"),
      },
    },
    { selector: "node.error", style: { "border-color": css("--bad") } },
    { selector: "node.unmanaged", style: { "border-color": css("--muted"), "border-style": "dashed" } },
    { selector: "node.net", style: { "background-color": css("--ok") } },
    { selector: "node.path", style: { "background-color": css("--accent"), "border-color": css("--accent") } },
    { selector: "node:selected", style: { "border-color": css("--text"), "border-width": 4 } },
    // An Infix device is drawn as Jack, the Infix penguin. The picture
    // has its own outline, so what the border and fill say on other
    // nodes is said with a glow behind it instead.
    {
      selector: "node.infix",
      style: {
        shape: "rectangle",
        width: 58,
        height: 44,
        "background-image": jack,
        "background-fit": "contain",
        "background-opacity": 0,
        "border-width": 0,
        "underlay-padding": 7,
        "underlay-shape": "round-rectangle",
        // Clear of the glow.
        "text-margin-y": 11,
      },
    },
    // A device with alarms glows in the colour of its worst alarm.
    // The glow is for alarms and nothing else. A picked network or a
    // path would otherwise hide them, and a network stays picked long
    // after the list it was picked in is out of sight.
    ...(["indeterminate", "warning", "minor", "major", "critical"].map((sev) => ({
      selector: `node.alarm-${sev}`,
      style: {
        "underlay-color": css(`--sev-${sev}`),
        "underlay-opacity": 0.6,
        "underlay-padding": 9,
        "underlay-shape": "round-rectangle",
      },
    })) as cytoscape.StylesheetJsonBlock[]),
    { selector: "node.infix.error", style: { "underlay-color": css("--bad"), "underlay-opacity": 0.45 } },
    // The devices of a picked network, and those on the path of a VLAN
    // that is being set up, get a ring outside the glow.
    { selector: "node.infix.net", style: { "outline-width": 3, "outline-color": css("--ok"), "outline-offset": 12, "outline-opacity": 1 } },
    { selector: "node.infix.path", style: { "outline-width": 4, "outline-color": css("--accent"), "outline-offset": 12, "outline-opacity": 1 } },
    // Running config that is not saved to startup.
    { selector: "node.unsaved", style: { "border-width": 3, "border-color": css("--warn"), "border-style": "dashed" } },
    // A frame, so a selected device still shows its glow.
    { selector: "node.infix:selected", style: { "border-width": 3, "border-color": css("--text") } },
    {
      selector: "edge",
      style: {
        width: 2,
        "line-color": css("--muted"),
        "curve-style": "bezier",
        label: "data(vlans)",
        "text-rotation": "autorotate",
        // A long list of VLANs wraps instead of asking for a long link.
        "text-wrap": "wrap",
        "text-max-width": `${labelWidth}px`,
        "source-label": "data(aPort)",
        "target-label": "data(bPort)",
        "source-text-offset": (e: cytoscape.EdgeSingular) => e.data("aOff") ?? portOffset,
        "target-text-offset": (e: cytoscape.EdgeSingular) => e.data("bOff") ?? portOffset,
        "font-size": 10,
        color: css("--muted"),
        "text-background-color": css("--bg"),
        "text-background-opacity": 1,
        "text-background-padding": "2px",
      },
    },
    { selector: "edge.wifi", style: { "line-style": "dotted", width: 3 } },
    { selector: "edge.mismatch", style: { "line-color": css("--warn"), "line-style": "dashed", color: css("--warn") } },
    // A picked link shows the ends that are left out to keep the map
    // readable, see shownPort.
    { selector: "edge:selected", style: { width: 4, "line-color": css("--text"), "source-label": "data(aFull)", "target-label": "data(bFull)" } },
    { selector: "edge.path", style: { width: 5, "line-color": css("--accent"), color: css("--text") } },
  ]);
}
applyStyle();
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", applyStyle);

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
  $("#empty").hidden = t.nodes.length > 0;
  $("#arrange").hidden = t.nodes.length === 0;
  // The map may have been sized before the stylesheet was applied.
  cy.resize();
  const pos = new Map<string, api.Pos>();
  cy.nodes().forEach((n) => void pos.set(n.id(), { ...n.position() }));
  for (const [id, p] of Object.entries(t.layout)) if (!pos.has(id)) pos.set(id, p);
  for (const id of [...pos.keys()]) if (!t.nodes.some((n) => n.id === id)) pos.delete(id);

  const first = cy.nodes().empty();
  const fresh = t.nodes.filter((n) => !pos.has(n.id));
  const auto = pos.size === 0;
  if (!auto) {
    fresh.forEach((n, i) => {
      const link = t.links.find((l) => (l.a.node === n.id && pos.has(l.b.node)) || (l.b.node === n.id && pos.has(l.a.node)));
      const near = link ? pos.get(link.a.node === n.id ? link.b.node : link.a.node)! : { x: 0, y: 0 };
      const angle = (i * 2 * Math.PI) / Math.max(fresh.length, 1) + near.x * 0.01;
      pos.set(n.id, { x: near.x + 130 * Math.cos(angle), y: near.y + 130 * Math.sin(angle) });
    });
  }

  cy.batch(() => {
    cy.elements().remove();
    cy.add(
      t.nodes.map((n) => ({
        group: "nodes" as const,
        data: { id: n.id, label: [n.label, ...netLabel(n.id), ...alarmLabel(n)].join("\n") },
        position: pos.get(n.id),
        classes: [
          !n.managed ? "unmanaged" : n.error ? "error" : "",
          n.info?.driver === "infix" ? "infix" : "",
          n.info?.config === "unsaved" ? "unsaved" : "",
          alarmClass(n),
        ].join(" "),
      })),
    );
    cy.add(
      t.links.map((l, i) => ({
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
        classes: [l.mismatch ? "mismatch" : "", l.wifi ? "wifi" : ""].join(" "),
      })),
    );
  });

  placePortLabels();
  if (auto && t.nodes.length > 0) {
    arrange();
  } else if (fresh.length > 0 || first) {
    fitView();
    persist(cy.nodes().filter((n) => fresh.some((f) => f.id === n.id())));
  }

  if (selected && cy.getElementById(selected).nonempty()) cy.getElementById(selected).select();
  else selected = null;
  const edge = cy.edges().filter((e) => e.data("key") === selectedLink);
  if (selectedLink && edge.nonempty()) edge.select();
  else selectedLink = null;
  if (!topo.nets.some((n) => n.prefix === selectedNet)) selectedNet = null;
  markNet();
  markPath();
  renderPanel();
  // The counts in the bar at the bottom follow what was just read.
  showStatus();
}

// markPath highlights the picked ends, and the switches and links
// between them once both ends are picked.
function markPath() {
  cy.elements().removeClass("path");
  if (!vlan) return;
  for (const e of [vlan.a, vlan.b]) {
    if (!e) continue;
    cy.getElementById(e.node).addClass("path");
    const host = hostOf(e);
    if (host) cy.getElementById(host.node).union(cy.getElementById(host.edge)).addClass("path");
  }
  const nodes = vlan.plan?.devices ?? vlan.route?.hops ?? [];
  const links = vlan.plan?.links ?? vlan.route?.links ?? [];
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
  for (const [k, v] of rows) if (v) dl.append(el("dt", k), el("dd", v));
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
function renderNets(panel: HTMLElement) {
  panel.append(el("p", "Select a device or a link on the map.", "hint"));

  // Which devices have alarms, the ones with the worst first. A click
  // goes to the device, where the alarms are listed.
  const alarmed = alarmNodes().sort(
    (a, b) => Number(severe(b.info!.alarms![0].severity)) - Number(severe(a.info!.alarms![0].severity)) || b.info!.alarms!.length - a.info!.alarms!.length,
  );
  if (alarmed.length) {
    panel.append(el("h2", "Alarms"));
    const table = el("table");
    const head = el("tr");
    head.append(el("th", "Device"), el("th", "Alarms"), el("th", "Worst"));
    table.append(head);
    for (const n of alarmed) {
      const a = n.info!.alarms!;
      const tr = el("tr", undefined, "pick");
      tr.append(el("td", n.label), el("td", String(a.length)), el("td", `${a[0].severity}: ${a[0].text || a[0].type}`, `sev-${a[0].severity}`));
      tr.onclick = () => {
        cy.elements().unselect();
        cy.getElementById(n.id).select();
      };
      table.append(tr);
    }
    panel.append(table);
  }

  panel.append(el("h2", "IP networks"));
  if (!net) {
    const add = el("button", "New network on a VLAN");
    add.onclick = () => {
      net = { vid: "", prefix: "", skip: new Set(), save: false };
      renderPanel();
    };
    panel.append(add);
  }
  if (topo.nets.length === 0) return;
  const table = el("table");
  const head = el("tr");
  head.append(el("th", "Network"), el("th", "Devices"));
  table.append(head);
  for (const n of topo.nets) {
    const open = n.prefix === selectedNet;
    const tr = el("tr", undefined, "pick" + (open ? " open" : ""));
    const names = [...new Set(n.members.map((m) => nodeLabel(m.node)))];
    tr.append(el("td", n.prefix), el("td", open || names.length <= 3 ? names.join(", ") : `${names.length} devices`));
    tr.onclick = () => {
      selectedNet = open ? null : n.prefix;
      markNet();
      renderPanel();
    };
    table.append(tr);
    if (!open) continue;
    for (const m of n.members) {
      const sub = el("tr", undefined, "sub");
      sub.append(el("td", m.address), el("td", `${nodeLabel(m.node)} ${m.port}`));
      table.append(sub);
    }
  }
  panel.append(table);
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
    if (!confirm(`Install ${file.files?.[0]?.name} on ${who}? Each device restarts.`)) return;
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
      if (!confirm("Cancel the upgrade? No device has restarted yet. What a device has installed is taken out of its boot order again.")) return;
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
      const ask =
        dst === "startup"
          ? `Write the config from ${file.files[0].name} to startup on ${count}? It takes effect when a device restarts.`
          : `Write the config from ${file.files[0].name} to running on ${count}? It takes effect at once, the devices furthest away first. A device that is cut off gets back what it had with a restart.`;
      if (!confirm(ask)) return;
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
  const ws = new WebSocket(`${scheme}://${location.host}/api/console/${encodeURIComponent(node.id)}?cols=${term.cols}&rows=${term.rows}`);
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
  drawPanel();
  const w = $("#panel").offsetWidth;
  if (w > panelWidth) setPanelWidth(w);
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
  $("#vlan").hidden = vlan !== null;
  if (net) panel.append(renderNet());
  if (addr) panel.append(renderAddr());
  if (unused) panel.append(renderUnused());
  if (upgradeBox) panel.append(upgradeBox);
  if (restoreBox) panel.append(restoreBox);
  if (vlan) panel.append(renderVlan());
  const link = topo.links.find((l) => linkKey(l) === selectedLink);
  if (link) renderLink(panel, link);
  const node = topo.nodes.find((n) => n.id === selected);
  if (!node) {
    if (!link) renderNets(panel);
    return;
  }

  panel.append(el("h2", node.label));

  if (!node.managed) {
    const others = (node.addresses ?? []).slice(1);
    panel.append(
      facts([
        ["State", "Seen through LLDP, not managed"],
        ["Address", node.address],
        // Tried too when it does not answer on the first.
        ["Also seen on", others.join(", ") || undefined],
      ]),
    );
    const link = topo.links.find((l) => l.a.node === node.id || l.b.node === node.id);
    const via = link && (link.a.node === node.id ? link.b.node : link.a.node);
    if (node.address && via) {
      const viaLabel = topo.nodes.find((n) => n.id === via)?.label ?? via;
      const btn = el("button", `Add with the credentials of ${viaLabel}`);
      btn.onclick = () => run(() => api.addDevice({ address: node.address!, like: via }));
      panel.append(btn);
    } else {
      panel.append(el("p", "It sent no management address. Add it by address in the bar above."));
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

// showStatus is the summary in the bar at the bottom: how many devices, how many
// that cannot be reached, and how many that would lose config on a
// restart.
function showStatus(note?: string) {
  const s = $("#status");
  const bad = topo.nodes.filter((n) => n.error && !topo.locked.includes(n.id)).length;
  const managed = topo.nodes.filter((n) => n.managed).length;
  const unsaved = unsavedNodes().length;
  s.className = "";
  s.textContent = (note ? note + " " : "") + `${managed} devices` + (topo.locked.length ? `, ${topo.locked.length} not logged in` : "") + (bad ? `, ${bad} unreachable` : "");
  if (unsaved) s.append(el("span", `, ${unsaved} with config not saved to startup`, "warn"));
  const alarmed = alarmNodes();
  if (alarmed.length) s.append(el("span", `, ${alarmed.length} with alarms`, alarmed.some((n) => severe(n.info!.alarms![0].severity)) ? "error" : "warn"));
}

// save copies running to startup on some devices, after asking.
async function save(nodes: api.Node[]) {
  if (nodes.length === 0) {
    showStatus("Nothing to save, every device has its running config in startup.");
    return;
  }
  const names = nodes.map((n) => n.label).join(", ");
  if (!confirm(`Save the running config to startup on ${nodes.length === 1 ? names : `${nodes.length} devices: ${names}`}?`)) return;
  const s = $("#status");
  s.className = "";
  s.textContent = "Saving…";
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
  }
}
$("#save").addEventListener("click", () => save(unsavedNodes()));

function showError(e: unknown) {
  const s = $("#status");
  s.textContent = e instanceof Error ? e.message : String(e);
  s.className = "error";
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
  const s = $("#status");
  s.className = "";
  s.textContent = "Working…";
  working++;
  try {
    render(await fn());
    showStatus();
  } catch (e) {
    showError(e);
  } finally {
    working--;
    buttons.forEach((b, i) => (b.disabled = was[i]));
  }
}

// The menus of the top bar. One is open at a time, and it closes when
// something in it is picked, or on a click or Escape anywhere else.
const menus = [...document.querySelectorAll<HTMLDetailsElement>("details.menu")];
for (const m of menus) {
  m.addEventListener("toggle", () => {
    if (m.open) menus.forEach((o) => o !== m && (o.open = false));
  });
  m.querySelector(".items")!.addEventListener("click", () => (m.open = false));
}
document.addEventListener("click", (e) => menus.forEach((m) => !m.contains(e.target as Node) && (m.open = false)));
document.addEventListener("keydown", (e) => e.key === "Escape" && menus.forEach((m) => (m.open = false)));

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
function askLogin() {
  const box = $<HTMLDialogElement>("#login-box");
  const p = topo.project;
  $("#project").textContent = p.name + (p.sealed ? " (locked)" : "");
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
$("#pass-remove").addEventListener("click", () => {
  if (confirm("Remove the project password? The logins are taken out of the project file and are asked for at every start.")) setProjectPassword("");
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
$<HTMLButtonElement>("#backup").addEventListener("click", async (e) => {
  const btn = e.currentTarget as HTMLButtonElement;
  const s = $("#status");
  btn.disabled = true;
  s.className = "";
  s.textContent = "Reading startup config from every device…";
  try {
    const b = await api.backup();
    const a = el("a");
    a.href = URL.createObjectURL(b.zip);
    a.download = b.name;
    a.click();
    URL.revokeObjectURL(a.href);
    const ok = b.devices - b.failed;
    s.textContent = `Backed up ${ok} of ${b.devices} devices to ${b.name}` + (b.failed ? ". The failures are listed in backup.txt in the zip." : "");
    if (b.failed) s.className = "error";
  } catch (err) {
    showError(err);
  } finally {
    btn.disabled = false;
  }
});
$("#vlan").addEventListener("click", () => {
  vlan = { vid: "", save: false, shortest: false };
  renderPanel();
});

run(api.getTopology).then(listen);
