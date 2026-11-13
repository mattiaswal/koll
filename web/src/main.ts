import cytoscape from "cytoscape";
import * as api from "./api";

const $ = <T extends HTMLElement>(sel: string) => document.querySelector<T>(sel)!;
const css = (name: string) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();

let topo: api.Topology = { nodes: [], links: [], layout: {} };
let selected: string | null = null;

const cy = cytoscape({
  container: $("#map"),
  minZoom: 0.3,
  maxZoom: 2.5,
});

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
        "font-size": 12,
        color: css("--text"),
        "background-color": css("--surface"),
        "border-width": 2,
        "border-color": css("--ok"),
      },
    },
    { selector: "node.error", style: { "border-color": css("--bad") } },
    { selector: "node.unmanaged", style: { "border-color": css("--muted"), "border-style": "dashed" } },
    { selector: "node:selected", style: { "border-color": css("--accent"), "border-width": 4 } },
    {
      selector: "edge",
      style: {
        width: 2,
        "line-color": css("--muted"),
        "curve-style": "bezier",
        "source-label": "data(aPort)",
        "target-label": "data(bPort)",
        "source-text-offset": 42,
        "target-text-offset": 42,
        "font-size": 10,
        color: css("--muted"),
        "text-background-color": css("--bg"),
        "text-background-opacity": 1,
        "text-background-padding": "2px",
      },
    },
  ]);
}
applyStyle();
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", applyStyle);

// render replaces the graph. A node keeps its place if it is on the map
// already or has a saved position. A new node lands next to a neighbor.
// Only a map with no positions at all is laid out automatically.
function render(t: api.Topology) {
  topo = t;
  const pos = new Map<string, api.Pos>();
  cy.nodes().forEach((n) => void pos.set(n.id(), { ...n.position() }));
  for (const [id, p] of Object.entries(t.layout)) if (!pos.has(id)) pos.set(id, p);
  for (const id of [...pos.keys()]) if (!t.nodes.some((n) => n.id === id)) pos.delete(id);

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
        data: { id: n.id, label: n.label },
        position: pos.get(n.id),
        classes: !n.managed ? "unmanaged" : n.error ? "error" : "",
      })),
    );
    cy.add(
      t.links.map((l, i) => ({
        group: "edges" as const,
        data: { id: `l${i}`, source: l.a.node, target: l.b.node, aPort: l.a.port ?? "", bPort: l.b.port ?? "" },
      })),
    );
  });

  if (auto && t.nodes.length > 0) {
    cy.layout({
      name: "cose",
      animate: false,
      padding: 60,
      idealEdgeLength: () => 180,
      nodeRepulsion: () => 600000,
      nodeDimensionsIncludeLabels: true,
    } as cytoscape.LayoutOptions).run();
    if (cy.zoom() > 1) cy.zoom({ level: 1, renderedPosition: { x: cy.width() / 2, y: cy.height() / 2 } });
    persist(cy.nodes());
  } else if (fresh.length > 0) {
    cy.fit(undefined, 60);
    if (cy.zoom() > 1) cy.zoom({ level: 1, renderedPosition: { x: cy.width() / 2, y: cy.height() / 2 } });
    persist(cy.nodes().filter((n) => fresh.some((f) => f.id === n.id())));
  }

  if (selected && cy.getElementById(selected).nonempty()) cy.getElementById(selected).select();
  else selected = null;
  renderPanel();
}

// Only managed devices have stable IDs worth saving a position for.
function persist(nodes: cytoscape.NodeCollection) {
  const out: Record<string, api.Pos> = {};
  nodes.forEach((n) => {
    if (!n.hasClass("unmanaged")) out[n.id()] = { ...n.position() };
  });
  if (Object.keys(out).length > 0) api.saveLayout(out).catch(showError);
}

cy.on("dragfree", "node", (e) => persist(e.target));
cy.on("select unselect", "node", () => {
  const sel = cy.nodes(":selected");
  selected = sel.length === 1 ? sel[0].id() : null;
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

function renderPanel() {
  const panel = $("#panel");
  panel.replaceChildren();
  const node = topo.nodes.find((n) => n.id === selected);
  if (!node) return;

  panel.append(el("h2", node.label));

  if (!node.managed) {
    panel.append(facts([["State", "Seen through LLDP, not managed"], ["Address", node.address]]));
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
    ]),
  );
  if (node.error) panel.append(el("p", node.error, "error"));

  if (i) {
    const peer = peers(node.id);
    const table = el("table");
    const head = el("tr");
    head.append(el("th", "Port"), el("th", "Type"), el("th", "Link"), el("th", "Connected to"));
    table.append(head);
    for (const p of i.interfaces) {
      const tr = el("tr");
      tr.append(el("td", p.name), el("td", p.type), el("td", p.operStatus, p.operStatus === "up" ? "up" : "down"), el("td", peer.get(p.name) ?? ""));
      table.append(tr);
    }
    panel.append(table);
  }

  const rm = el("button", "Remove from project");
  rm.onclick = () => run(() => api.removeDevice(node.id));
  panel.append(rm);
}

function showError(e: unknown) {
  const s = $("#status");
  s.textContent = e instanceof Error ? e.message : String(e);
  s.className = "error";
}

// run performs one API call that returns the new topology, with the
// buttons disabled while it is in flight.
async function run(fn: () => Promise<api.Topology>) {
  const buttons = document.querySelectorAll<HTMLButtonElement>("button");
  buttons.forEach((b) => (b.disabled = true));
  const s = $("#status");
  s.className = "";
  s.textContent = "Working…";
  try {
    render(await fn());
    const bad = topo.nodes.filter((n) => n.error).length;
    const managed = topo.nodes.filter((n) => n.managed).length;
    s.textContent = `${managed} devices` + (bad ? `, ${bad} unreachable` : "");
  } catch (e) {
    showError(e);
  } finally {
    document.querySelectorAll<HTMLButtonElement>("button").forEach((b) => (b.disabled = false));
  }
}

$<HTMLFormElement>("#add").addEventListener("submit", (e) => {
  e.preventDefault();
  const form = e.target as HTMLFormElement;
  const f = new FormData(form);
  run(() =>
    api.addDevice({
      address: String(f.get("address")),
      username: String(f.get("username")),
      password: String(f.get("password")),
    }),
  ).then(() => (form.elements.namedItem("address") as HTMLInputElement).value = "");
});
$("#refresh").addEventListener("click", () => run(api.refresh));

run(api.getTopology);
