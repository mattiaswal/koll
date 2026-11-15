# koll

Web application for configuring a network of RESTCONF devices as one
unit. Built for Infix, meant to work with any RESTCONF device.

Status: device inventory, topology map, and VLANs between two edge
ports on Infix switches.

## Build and run

Needs Go and Node.js.

    make
    ./koll            # serves http://127.0.0.1:8080, project in network.json
    make sim                # nine real Infix switches in QEMU, nothing saved
    make fakesim            # ten fake switches with hosts, nothing saved

Add one device by address. Its credentials are tried on every LLDP
neighbor it reports, and on theirs, so one device usually brings in the
whole network. A neighbor that does not accept them shows up dashed on
the map and can be added with its own credentials.

## Trying it without hardware

`make sim` boots nine Infix virtual machines in QEMU, wired as a ring of
four with access switches chained off it, and opens the tool on them.
They come up in well under a minute with KVM. Stop with Ctrl-C, which
also stops the machines. Nothing is saved between runs.

It needs:

- `qemu-system-x86_64` with `qemu-img`, and KVM.
- An Infix x86_64 image. `INFIX_IMAGE` says where, the default is
  `~/src/github.com/kernelkit/infix/output-x86/images`.
  - A current build with `infix-x86_64.disk` is booted from that disk
    through UEFI, like real hardware. This needs the OVMF firmware in
    `/usr/share/OVMF`. It is the only way the machines have slots to
    install software into, so the only one where Upgrade can be tried.
    The `infix-x86_64.pkg` next to the disk image is a file to try it
    with.
  - Without OVMF, a current build is booted from `bzImage` and
    `infix-x86_64.raw`.
  - An older release with `bzImage` and `rootfs.squashfs` also works,
    and needs `mkfs.ext4`.
- A host bridge with an IPv4 /24 address that QEMU's bridge helper may
  use, see `/etc/qemu/bridge.conf`. The default is libvirt's `virbr0`,
  set `QEMU_BRIDGE` for another. Each machine gets a management port
  on it with an address from .201 and up.
- About 450 MB of memory per machine.

The ports between the machines are QEMU UDP sockets on 127.0.0.1 from
port 21000, so nothing needs root. A factory fresh Infix has no IPv4
address, so each machine gets its management address set and saved
through its serial console at boot. Only one such network can run at a time.

Only the first machine is added to the project. The rest are found by
following LLDP from it, which takes up to half a minute after boot.
That needs an Infix that reports the management address of its LLDP
neighbors. With an older one the rest are added by address after 45
seconds instead. Your own machine may show up as a neighbor on every
mgmt port if it speaks LLDP on the bridge.

`make fakesim` runs against fake devices built into the tool instead.
It starts at once and needs nothing installed, and it has hosts and a
wifi link, which the QEMU network does not. The fakes only know what
the tool asks for, so what works there may still fail on real Infix.

## IP networks

The addresses on every interface are read and grouped by network. Each
device on the map lists its IPv4 addresses under its name. With nothing
selected, the side panel lists all networks and who is on them. Click a
network to mark its devices on the map.

## IP addresses

Select a device to see its addresses. Add one by picking the interface
and typing the address with its prefix length, or press Remove next to
one. Either way the tool first shows what will change and what is wrong
with it, and writes nothing until you press Apply.

It refuses an address that another device or interface already has, a
second interface of the same device in the same network, the network
and broadcast addresses, and an address on a bridge port. Only an
address that is set in the configuration can be removed, not one the
device got from DHCP or by itself. Removing the address the tool
reaches the device on takes an extra tick in a box, since it cuts the
tool off.

### A network on a VLAN

New network on a VLAN, in the list of IP networks, puts switches on one
IP network in one go. Give the VLAN and the network, and tick the
switches, out of those that carry the VLAN. Each gets the next free
address in the network.

On a VLAN filtering bridge the address does not go on a port or on the
bridge. Each switch gets a VLAN interface on top of its bridge, `vlan10`
for VLAN 10, and the bridge itself becomes a tagged member of the VLAN
so that frames reach that interface. A switch that already has an
address in the network keeps it. If one of the switches cannot be done,
nothing is written to any of them.

## Links

Wired links come from LLDP. Wifi links come from the radio state: an
access point lists its stations, a station names the access point it is
on, and mesh points list their peers. Wifi links are dotted on the map.
A station that is not a managed device, such as a phone, is not drawn.

Click a link to see what each end reports: link state, speed, spanning
tree state, the VLANs it carries and for wifi the signal and rates. A
link where some VLAN does not get across is drawn dashed in the warning
colour. A VLAN gets across when both ends carry it the same way, or
when it is untagged towards a port with no VLANs at all, which is how
an access port meets a plain port.

## Unused ports

Disable unused ports in the top bar reads every device again and lists
the Ethernet ports that are switched on but have no link. Nothing is
changed until you press the button under the list. The devices are then
read once more, and a port where the link came up in the meantime is
left alone.

A switched off port stays dark when something is plugged into it.
There is no button to switch ports on again yet, that is done on the
device.

## Upgrade

Upgrade in the top bar installs new software on all devices of one
type. Pick the type, the software file and a canary. Devices are of the
same type when they report the same software compatibility, such as
`infix-x86_64`, which is what decides whether a file fits.

The canary goes through the whole upgrade alone first: it installs the
file, restarts, and has to come back running the new software. If it
does not, the upgrade stops and no other device is touched. If it does,
the others install the file, four at a time. When all of them have, they
are restarted in one go to keep the outage short, but in order: the
ones furthest from this machine first. A device that others are reached
through must not go down before they have been told to restart. The
order comes from the map, counting links from where this machine is on
it. If a device still answers on its old run afterwards, the restart is
asked for again. One device failing does not hold back the rest.

A device that does not answer is not given up on at once. One on a poor
link drops off the network now and then, so the tool keeps trying for
five minutes before it calls the device failed, and shows that it is
waiting. Pick a canary with a good connection: while the tool waits for
the canary, nothing else happens.

The devices fetch the file themselves over HTTP, from this machine on
the address that faces them, on a port opened for the upgrade and
under a path that cannot be guessed. A firewall on this machine has to
let them in. The tool cannot tell what version a file holds, so it
judges an upgrade by the device starting from the slot that was
written.

## Alarms

The active alarms of every device are read with the rest. A device with
alarms glows on the map in the colour of its worst alarm, from red for
critical over orange and amber to yellow for a warning, and has a line
under its name saying how many. The top bar counts the devices
with alarms. With nothing selected, the side panel lists them, worst
first, and a click goes to the device, where each alarm is listed with
its severity, text and time.

Alarms are kept current while a page is open. Every ten seconds each
device is asked when its alarm list last changed and how many alarms it
has, which is one small request, and the alarms are read again only
where that answer is new. `-alarm-poll` sets the interval, and 0 turns
it off. Everything else on the map is only read on Refresh and after a
change made with the tool.

This is the standard `ietf-alarms` model, which Infix has. Infix raises
an alarm for every port that is switched on and has no link, so a
switch with unused ports always has alarms until those ports are
switched off, which Disable unused ports does.

## Unsaved config

Every time the devices are read, the running config of each is compared
with its startup config. A device where they differ would lose
something on a restart. It gets a dashed frame in the warning colour on
the map, a line in its panel, and is counted in the top bar.

An empty container needs care in that comparison. A plain YANG
container only groups things, and a device may have an empty one in
running and not in startup without anything having been changed. Infix
does. A presence container is a setting by being there, such as
`ietf-ip:ipv6` on an interface, which turns IPv6 on with its defaults.
The two look the same in the data, so the tool reads the YANG models
from the device, once per software version, to know which is which. A
device that does not hand its models out at `/yang/` has all its empty
containers left out of the comparison.

Save to startup in the top bar saves on every such device, after
listing them. The button in a device's panel saves on that one. The
"Save to startup" tick boxes on the changes the tool makes do the same
thing right away.

## Backup

Backup in the top bar reads the startup config of every device and
downloads them as one zip, a JSON file per device named after its
hostname. The files are indented so two backups can be compared with
diff. A device that cannot be read does not stop the others. It is
listed in `backup.txt` in the zip.

The files hold what the device holds: password hashes and, depending on
the device, private keys. Store the zip accordingly.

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
    internal/qemu       real Infix virtual machines for -qemu
    internal/server     HTTP API for the UI, and the SSH console
    web                 frontend (TypeScript, Cytoscape.js)
