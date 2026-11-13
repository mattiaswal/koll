# koll

Web application for configuring a network of RESTCONF devices as one
unit. Built for Infix, meant to work with any RESTCONF device.

Status: device inventory, topology map, and VLANs between two edge
ports on Infix switches.

## Build and run

Needs Go and Node.js.

    make
    ./koll            # serves http://127.0.0.1:8080, project in network.json
    ./koll -sim       # ten simulated switches with hosts, nothing saved

Add one device by address. Its credentials are tried on every LLDP
neighbor it reports, and on theirs, so one device usually brings in the
whole network. A neighbor that does not accept them shows up dashed on
the map and can be added with its own credentials.

## IP networks

The addresses on every interface are read and grouped by network. Each
device on the map lists its IPv4 addresses under its name. With nothing
selected, the side panel lists all networks and who is on them. Click a
network to mark its devices on the map.

## Links

Wired links come from LLDP. Wifi links come from the radio state: an
access point lists its stations, a station names the access point it is
on, and mesh points list their peers. Wifi links are dotted on the map.
A station that is not a managed device, such as a phone, is not drawn.

Click a link to see what each end reports: link state, speed, spanning
tree state, the VLANs it carries and for wifi the signal and rates. A
link where the two ends disagree on the VLANs is drawn dashed in the
warning colour.

## Console

Select a device and press Console to get a terminal on it under the
map. The server logs in over SSH on port 22 with the credentials the
device was added with. The host key is stored the first time and has to
be the same after that.

## VLAN between two ports

Press New VLAN and click the two ends, then give a VLAN ID. An end is
either a host on the map, where the tool knows which switch port it sits
on, or a switch, where you pick the port yourself. Preview shows the path and
what changes on each switch. A picked port becomes an untagged access
port. If you pick the uplink, the port towards the other end, the VLAN
just arrives tagged on it and no access port is set. Every link between
the ends carries the VLAN tagged, also on the switches you never
clicked. Apply writes it to running config, and to
startup if you tick the box.

Limits so far:

- Only the Infix bridge model is written. Other devices are refused.
- Wifi links are never used for the path.
- The path is the shortest one over LLDP links. In a ring, spanning tree
  may forward another way, and then the VLAN has to be added on that
  path too.
- Apply stops at the first switch that fails. Switches written before it
  keep the change.
- Nothing is removed. A port that is an access port in another VLAN is
  refused, not moved.
- The tool does not remember which VLANs it made.

The project file stores device passwords in clear text, mode 0600. The
UI has no login, so keep it on localhost. Anyone who can open the UI can
configure the devices and get a shell on them. Requests from other web
sites are refused.

## Layout

    internal/restconf   RESTCONF client
    internal/device     reads identity, YANG modules, interfaces, LLDP
    internal/topology   builds the graph from LLDP neighbors
    internal/project    inventory and map layout, saved as JSON
    internal/vlan       path between two ports and the config along it
    internal/sim        fake devices for tests and -sim
    internal/server     HTTP API for the UI, and the SSH console
    web                 frontend (TypeScript, Cytoscape.js)
