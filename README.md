# Koll

Koll shows a network of [Infix](https://github.com/kernelkit/infix)
devices as one map and lets you change it as one thing. You point at the
two ends of what you want, and the switches in between are worked out
and configured for you.

The name is Swedish. To "ha koll" on something is to keep an eye on it
and have it under control. Koll asks every device who its neighbors are,
over LLDP, and that is how it finds the network. Then it goes in over
RESTCONF and changes things. The command is `koll`.

Almost everything Koll configures needs Infix's own YANG models.
Bridges, VLANs, VLAN interfaces and software upgrade are all written
through them, so on a device that is not Infix there is little Koll
can change. Such a device can still show up on the map with its ports,
addresses and alarms, since those are read from standard models, but
Koll has only been run against Infix. See
[How it talks to the devices](#how-it-talks-to-the-devices).

![Koll with a VLAN being planned between two ports](doc/overview.png)

The picture shows a VLAN being set up between the hosts `pc1` and `pc4`.
Only the two hosts were picked by hand. Koll worked out the three
switches the VLAN has to pass and what changes on each. The devices here
and in the other pictures are the fake ones built into Koll, started
with `make fakesim`.

## What it does

See the network:

- A map of the devices and the links between them, wired and wifi.
- Hosts that say nothing over LLDP, such as phones and cameras, each
  on the port or the access point it was found on.
- What every link carries: speed, VLANs, spanning tree state, signal.
- The IP addresses and networks in use, and who is on each.
- Alarms, on the device that has them, as they happen.
- Changes as they happen, without a refresh: a link that goes down, a
  neighbor that appears, a setting someone else changed.
- Which devices have changes that are not saved to startup.

Change the network:

- A VLAN between two ports or two hosts, across any number of switches.
- An IP network on a VLAN, with addresses handed out.
- An SSID on several access points, on the bands you pick, in a VLAN
  if it should have one.
- IP addresses on single interfaces.
- Switch off every port that is not in use.
- Save running config to startup, on one device or all.

Look after the devices:

- Back up the startup config of every device in one zip.
- Upgrade all devices of one type, with one of them going first.
- A console on any device, in the browser.

Nothing is written to a device before you have seen what will change
and pressed a button to apply it. A change to several devices is
written to the one furthest away first.

## Install

A release has a Debian package for amd64, arm64 and armhf, the plain
`koll` binary for the same three, and a program for Windows. The
package installs with `sudo apt install ./koll_*.deb`.

To build it yourself you need:

- Go 1.27 or newer
- Node.js 20 or newer, with npm
- make

Node.js is only needed to build. What comes out is one binary with the
web UI inside it, and nothing else has to be installed with it.

In the source directory:

    make
    sudo make install

That puts `koll` in `/usr/local/bin`, and an entry for it in the menu
of the desktop. To install somewhere else, set `PREFIX`. In your home
directory it needs no sudo:

    make install PREFIX=$HOME/.local

`make uninstall` removes it again, with the same `PREFIX`. `DESTDIR` is
put in front of the path, for building a package.

### A Debian package

    make deb

This builds `koll_<version>_<arch>.deb` in the source directory, for
Debian, Ubuntu and what is made from them. It needs `dpkg-deb`, which
is there on such a system, and installs with

    sudo apt install ./koll_*.deb

The version is the latest git tag, such as `v1.2`. Without a tag it is
the date and the commit. The same version is in the program: `koll
-version` prints it, and the page shows it at the bottom of the rail. A
`koll` built with `go build` alone, without make, says `dev`.

`make deb DEB_ARCH=arm64` builds for another architecture. `armhf`,
`i386` and `riscv64` are the others it knows. The maintainer is your
git name and email, or `DEB_MAINTAINER`.

The package has the binary, the entry in the menu of the desktop and
its icon. It recommends Chromium, for the window, and depends on
nothing.

`go install` does not work on its own. The web UI is built with npm
first and is not checked in, so the build has to go through `make`.

To try it without installing, `make` and then `./koll` is enough.

### Windows

A release has `koll-windows-amd64.exe`, which needs nothing installed.
To build it yourself, on any system:

    make web/dist
    GOOS=windows GOARCH=amd64 go build -o koll.exe .

Start it from a terminal as on Linux. `koll.exe` shows the window
with Edge, which Windows has, or with Chrome, Chromium, Brave or
Vivaldi when one of them is installed. `-tui` works in Windows
Terminal and in the old console. The projects are in `koll` under
`%AppData%`.

Two things are not there on Windows. `-qemu` is for Linux. And a second
`koll.exe` starts a second Koll instead of opening a window on the
first, so do not start two on one project.

## Getting started

    koll

This shows the UI in a window of its own, and asks which project to
open. The last line of the list is a new project, which you give a
name. Koll stops when the window is closed. To have the UI in a browser
instead, or in the terminal, see [Without the
window](#without-the-window) and [In a terminal](#in-a-terminal).

Add one device by address, with its user and password. Koll then lists
the neighbors that device reports and asks whether to try the same
login on them. Say yes, and tick the box to go on to what is found
behind them, and one device usually brings in the whole network. A
neighbor that does not accept the login is drawn dashed and can be
added with its own.

Koll asks first because a neighbor says itself what it is called and
where it is reached, over LLDP, and nothing proves it. The login is
sent to that address. Something plugged into a port can claim to be a
switch to be sent the password of the network. So look at the list, and
untick what you do not know. The count of neighbors in the lower right
corner brings the question back.

The next time Koll is started it knows the devices but not the login,
and asks for it. One login is tried on all the devices in the project.
Those that do not take it are asked for again, so a network with two
logins takes two rounds. Later puts the question away, and the Log in
button in the top bar brings it back. A device whose password has been
changed is asked for the same way.

A device with several addresses advertises one of them over LLDP, and it
can be one there is no route to from where Koll runs. So Koll tries
every address a neighbor may have: all it advertises, and the ones the
devices already on the map have seen its MAC address answer for, in
their ARP and IPv6 neighbor tables.

It tries them in this order and uses the first that answers:

1. An address in the same network as the address Koll reaches
   the device next to it on. That network is known to work from here.
2. An address in another network that the device next to it has an
   interface in.
3. The rest, in the order the neighbor advertises them, IPv4 first.

The devices and the layout of the map are saved in the project, one
file for each network, in `koll` in your config directory. To use a
file somewhere else, name it:

    koll -project ~/networks/home.json

The directory has to exist. Koll then asks nothing and opens that file.

| Flag | Default | |
|---|---|---|
| `-listen` | | Where the UI is served. A port of Koll's own choosing on localhost, and `127.0.0.1:8080` with `-noui`. |
| `-host` | | Host names the UI may be opened under, with commas between. |
| `-project` | | The project file. Without it Koll asks which project to open, and `-noui` uses `network.json`. |
| `-watch` | `true` | Follow each device and show changes as they happen. |
| `-noui` | | Show no window and serve the UI only, see below. |
| `-browser` | | The browser the window is shown with. |
| `-tui` | | Show the UI in the terminal, see below. |
| `-qemu` | | Run against Infix in QEMU, see below. |
| `-qemu-bridge` | `virbr0` | Host bridge for the virtual machines. |
| `-sim` | | Run against built-in fake devices, see below. |
| `-version` | | Say which version of Koll this is, and stop. |

### The window

    koll

The entry in the menu of the desktop starts Koll the same way. The web
server is there behind the window, on a port of its own choosing on
localhost.

The projects are kept in `koll` in your config directory,
`~/.config` on most systems, one file for each. Before anything else
the window asks which of them to open, in a list that says how many
devices each has and whether it has a password. If it has one, Koll
asks for it next. The last line of the list is a new project, which
you give a name. A `network.json` that an older Koll left there is the
project `network`. To open another project, start Koll again. With
`-project` Koll asks nothing and opens that file.

Started a second time while it runs, Koll opens one more window on the
one that runs.

The window is that of an installed browser of the Chromium kind, in its
app mode: Chromium, Chrome, Brave, Edge or Vivaldi, the first one found.
`-browser` names another. It runs apart from the browser you use
otherwise, with a profile of its own, and as a private window, so it
does not offer to remember the passwords of the devices. The width of
the panel is for the same reason not remembered between runs. Without
such a browser, use `-noui` or `-tui`.

### Without the window

    koll -noui

This serves the UI and shows nothing, for a browser of your own choice
or for a machine that is reached from another. Koll says where it
serves, with a key at the end:

    serving on http://127.0.0.1:8080/#key=5f0c...

Open that address. The browser remembers the key, so after the first
time http://127.0.0.1:8080 is enough. The key is the same every time
Koll is started. See [Before you put it on a
network](#before-you-put-it-on-a-network) for what it is for.

The project is `network.json` in the directory Koll is started from,
unless `-project` names another. Start it somewhere else and you get
another, empty, project. Koll runs until it is stopped with Ctrl-C.

### In a terminal

    koll -tui

This shows the UI in the terminal Koll is started in, for where there is
no desktop: over SSH, or on a console. It asks for the login the same
way the page does, and before that which project to open, among the
same ones as the window has. Tab fills in a name, and a name that is not
there makes a new project. With `-project` it opens that file. Do not
run both on one project at a time, since each writes the file.

There are four lists: the devices, the links between them, the alarms
and the IP networks. Enter on a device, or on an alarm, opens the device
with its addresses, alarms and ports.

| Key | |
|---|---|
| Up, Down, PgUp, PgDn, `j`, `k` | Move the cursor. |
| Enter | Open the device. |
| Esc | Back to the list, out of a question, or put away what is shown. |
| Tab, `1` to `4` | Another list. |
| `r` | Read every device again. |
| `a` | Add a device. |
| `n` | Try the login on the neighbors that are not managed, after asking. |
| `/` | Find a device by name, address, model or MAC. Enter alone goes to the next. |
| `l` | Log in to the devices that need it. |
| `P` | Give the project password, or set, change or remove it. |
| `s` | Save to startup, on the open device or on all, after asking. |
| `p` | List the unused ports, and switch them off after asking. |
| `u` | Upgrade all devices of one type, or show the upgrade that runs. |
| `b` | Backup, written as a zip to the directory Koll was started in. |
| `R` | Restore from a backup zip, to running or startup, after showing which devices differ. |
| `q` | Quit. |

In an open device:

| Key | |
|---|---|
| `c` | Console on the device. |
| `d` | Remove the device from the project, after asking. |
| `x` | On a port: shelve its link alarm, or take it back. |
| `i` | On a port: add an IP address. |
| `-` | On an address: remove it. |

An address change shows what it means before it is written, as on the
page, and asks whether to save to startup. An upgrade asks for the type
of device, the software file, which is a path on the machine Koll runs
on, and the canary. Tab fills in the path as in a shell. It then shows
each device as it goes. Putting that away with Esc does not stop the
upgrade, and `u` shows it again. `c` cancels it, after asking, until
the devices are restarted.

The console takes over the terminal until you log out of the device.
Ctrl-] closes it from this end. It is the same session as the page
gives, with the same login and stored host key.

Changes show as they happen, as on the page. A new VLAN and a new IP
network on a VLAN are made by pointing at the map, and are not here.
The page is served at the same time for those, at the address in the
top right corner: a port of its own choosing on localhost, unless
`-listen` says another. Colors are left out when `NO_COLOR` is set.

The screen is drawn with plain terminal escape sequences and not with
the curses library, which would have to be linked in.

### Before you put it on a network

The UI has no login of its own. Once the devices are logged in to,
anyone who can open the UI can configure them and get a shell on them,
so keep it on localhost. Requests from other web sites are refused.

Localhost is every user of the machine, so the UI also wants a key. It
is in the address Koll gives when it starts, after `#key=`, and nothing
is answered without it. Koll makes the key once and keeps it in
`koll/key` in your config directory, readable by you only. Remove the
file to get a new one. The window and `-tui` are given the key by Koll.

The UI answers when it is opened by IP address or as `localhost`. Under
any other name it refuses, unless the name is given with `-host`. This
stops a web site from pointing its own name at your machine and reaching
the UI through your browser that way.

The project file holds the addresses of the devices and where they are
on the map. Without a project password it does not hold their users or
passwords. Those are asked for in a login window when Koll has been
started, and are kept in memory until it is stopped. A project file from
an older version has them in clear text, and is written again without
them the first time it is opened.

With a project password, set under Project in the rail or with `P`
in the terminal, the logins are saved in the project file. Koll then
asks for the project password at start, in place of the logins. A login
given later, for a new device or one whose password was changed, is
saved as well.

The logins are one block in the file, encrypted with AES-256-GCM under
a key made from the password with Argon2id. The addresses and the map
are not encrypted. The password itself is stored nowhere. If it is
forgotten, set a new one: the saved logins are lost and are asked for
once more, the rest of the project is as it was. Anyone who has the
file can try passwords against it for as long as they like, so pick one
that is not easy to guess.

Device certificates are not verified against an authority, since they
are usually self signed. A device is held to the certificate it showed
the first time it was read, and to the SSH host key it showed the first
time the console connected. Both are stored in the project file. If
one of them changes, Koll does not send the login and says so on the
device. That happens when a device is reinstalled or reset to factory
settings: remove it from the project and add it again. If the device
was not touched, someone may be between it and Koll.

A login is saved for the address it was given for. If the address of a
device is changed in the project file, the project does not open with
its password until the address is put back.

## Trying it without hardware

### Real Infix in QEMU

    INFIX_IMAGE=/path/to/infix-x86_64.qcow2 make sim

This boots nine Infix virtual machines, wired as a ring of four with
access switches chained off it, and opens Koll on them. The two
switches at the ends of the chains have a wifi link between them. They
are up in well under a minute with KVM. Closing the window stops them,
and so does Ctrl-C. Nothing is kept between runs.

It needs:

- `qemu-system-x86_64` with `qemu-img`, and KVM.
- An Infix x86_64 disk image, `infix-x86_64.qcow2` or the raw
  `infix-x86_64.disk`. Set `INFIX_IMAGE` in the environment to the
  file. There is no default. The image is not changed: every machine
  gets a copy on write overlay of it.
- The OVMF firmware in `/usr/share/OVMF`, to boot the image like real
  hardware does.
- A host bridge with an IPv4 /24 address that QEMU's bridge helper may
  use, see `/etc/qemu/bridge.conf`. The default is libvirt's `virbr0`,
  `QEMU_BRIDGE` picks another. Each machine gets a management port on
  it, with an address from .201 and up.
- About 450 MB of memory per machine.

The ports between the machines are QEMU UDP sockets on 127.0.0.1 from
port 21000, so nothing needs root. A factory fresh Infix has no IPv4
address. Each machine gets its management address set and saved through
its serial console at boot. Only one such network can run at a time.

The wifi link is between simulated radios, the way Infix's own tests do
it. It needs an image built with virtual wifi
(`BR2_PACKAGE_FEATURE_WIFI_HWSIM`), which is on in Infix's x86_64
defconfig. Each of the two machines gets a radio, and a port named
`radio0` that stands in for the air: Infix carries what the radio sends
over it, on a QEMU multicast socket. That port shows in Koll as an
Ethernet port with link. A real device has no such port. On an image
without virtual wifi the network starts without the link, and says so.

`INFIX_IMAGE` can also be the images directory of a build. Then the
disk image in it is used if OVMF is there. Without OVMF the machines
boot straight from the kernel in that directory, and then they have
nowhere to install software, so Upgrade cannot be tried. An older Infix
release, with `bzImage` and `rootfs.squashfs`, boots that way too, and
needs `mkfs.ext4`.

To try an upgrade, use the `infix-x86_64.pkg` that sits next to the
image.

### Fake devices

    make fakesim

This opens Koll on ten fake switches built into it. It starts at
once and needs nothing installed. It also has hosts on the access
ports, two phones on an access point and a few more alarms, which the
QEMU network does not.

The fake devices only know what Koll asks them. Several bugs were
only found on real Infix, so what works here is not proof.

## The map

The page has four views, picked in the rail to the left or with the
keys `1` to `4`: the map, and lists of all devices, all alarms and all
IP networks. The lists are the same network, to sort and to read. Under
the views the rail has what can be done: Configure, Devices and Project.

The top bar has a field to find a device by name, address or MAC (`/`).
The counts of devices, alarms and devices that need something are in the
lower right corner of the view. A count leads to where that is. The
button with the half moon switches between light and dark. Without it
the page follows the system.

Infix devices are drawn as Jack, the Infix penguin. Other managed
devices are a plain tile. A device that is only seen through a neighbor,
such as a PC or a switch nobody has added, is a smaller tile with a
picture of what its name says it is.

Under a device is its name. Hold the pointer on it for its addresses,
model, software and worst alarm.

The first time, the map is laid out with as few crossing links as
Koll can find. After that every device stays where it is, and where
you drag it. Arrange, in the corner of the map, lays the whole map out
again. The buttons in the lower corner zoom, and show the whole network.

Click a device for its ports, addresses, software and alarms. Click a
link for what each end reports. That is shown in a panel to the right
of the map, and is gone when nothing is picked. The panel grows to fit
what it shows and then stays that wide. Drag its edge to set the width
yourself. In a list, a click picks the device and a double click shows
it on the map.

![The map](doc/map.png)

What the look of a device says:

| | |
|---|---|
| Number at the upper corner | How many alarms it has, in the color of the worst one: critical, major, minor, warning. |
| Red all around | It has a critical alarm. |
| Small square at the lower corner | Its running config is not saved to startup. |
| Red frame | It does not answer. |
| Orange frame | It is the one you picked. |
| Orange ring | It is on the path of the VLAN you are setting up, or on the IP network you picked in the list. |
| Dashed frame | It is not managed. |

And a link:

| | |
|---|---|
| Label | The VLANs it carries, and for wifi the network name and signal. |
| At the ends | The port names, when the map is zoomed in, and on the links of a picked device. A device that is not managed has only the MAC address it was heard from, which is shown when the link is picked. |
| Dotted | A wifi link. |
| Thin and pale | It goes to a device that is not managed. |
| Orange | It is picked, or it goes to the device you picked. |
| Thick and orange | It is on the path of the VLAN you are setting up. |
| Dashed in the warning color | Some VLAN does not get across it. |

### Links

Wired links come from LLDP. Wifi links come from the radio state: an
access point lists its stations, a station names the access point it is
on, and mesh points list their peers.

Two stations on one access point hear each other's LLDP, because the
access point relays it. That is not a link, and it is not drawn.

A VLAN gets across a link when both ends carry it the same way, or when
it is untagged toward a port with no VLANs at all, which is how an
access port meets a plain port. Anything else is marked.

### What does not speak LLDP

A phone or a camera says nothing over LLDP. It is on the map all the
same, where it was found. A wifi client is drawn on the access point
interface it is on, from the list of stations. A wired host is drawn on
the port it is plugged into, from the MAC table of the bridge. The
switches further in learn the same MAC address on the link that leads
to it, and those are left out. Reading the MAC table takes an Infix
with the `get-forwarding-database` action. Without it only the wifi
clients are found.

Such a node is named by its host name when an Infix device knows one.
That is the name it asked a DHCP server on an Infix device with, or the
name it gives itself over mDNS. Without a name it is named by an IP
address when a managed device has one for its MAC address in the ARP or
neighbor table, and by the MAC address when not.

Its place is not saved until it is moved, since a phone comes and goes.
Until then the hosts of one device are spread around it. What the link
to such a node carries, the SSID, the signal and the VLAN, is shown
when the node or the link is picked. The password of a device is never
tried on it.

Hide unmanaged, on the map, takes away everything that is not managed:
these, and the LLDP neighbors too. Show unmanaged puts them back. The
choice is kept in the browser.

The field beside the button shows only a part of them. It takes words,
and an unmanaged device stays on the map if it matches every one:

    b8:27          a part of the MAC address, the name or an address
    laser-IoT      a part of the SSID a client is on
    access2        a part of the name of the device it was found on
    vlan 77        on a port or an SSID in that VLAN
    wifi           a wifi client, or wired for a host from a MAC table,
                   or lldp for a neighbor
    -vlan 77       a minus leaves out what matches the word

So `wifi -vlan 77` is the wifi clients outside VLAN 77. The count beside
the field says how many are shown. The VLAN is that of the port or SSID
on the managed device, so everything behind a trunk port matches every
VLAN on it. Finding a device with the search in the top bar clears the
field if the device was filtered away.

### What is current and what is not

The map follows the network by itself. Koll holds a notification
stream open to each device, RESTCONF over server-sent events, and the
device says when something on it changes: an interface or its addresses,
the LLDP neighbors, the alarms, or the configuration. Koll then reads
that device again and tells the page over a stream of its own. A change
shows in under a second on a network where the devices answer quickly.
Koll asks for nothing on a timer, so a network where nothing happens is
left alone.

While you type in a field or drag a device, the page holds back what
is new until you are done.

This needs a device that serves the streams and reports changes to its
state, which Infix does with the changes planned for v26.11. A device
that does not is not followed. It is as it was when it was last
read, its panel says so, and Refresh reads it again. Koll keeps
trying to open its streams, so it is followed once it serves them.

A device that stops answering shows as unreachable when its stream
breaks. That can take a couple of minutes for a device that goes
silent, since a quiet stream is normal.

## VLAN between two ends

Pick New VLAN under Configure and click the two ends, then give a
VLAN ID.

An end is either a host on the map, where Koll knows which switch
port it is on, or a switch, where you pick the port. The path lights up
as soon as the second end is picked. Preview lists what changes on each
switch. Apply writes it.

A picked port becomes an untagged access port, with its PVID set. If you
pick the port that leads toward the other end, the VLAN arrives tagged
on it and no access port is set there. Every link between the
ends carries the VLAN tagged, also on the switches you never clicked.

"Between the ends" means every link that traffic from one end to the
other could take, and the shortest way is only one of them. In a ring
that is both ways around, and with two cables between two switches it
is both cables.
Which of them forwards is up to spanning tree, and that changes when a
link is lost, so the VLAN has to be on all of them to keep working. A
branch that leads nowhere between the ends is left alone. Tick "Shortest
path only" to leave the redundant links out.

Things to know:

- If a switch has a bridge that does not filter on VLAN, adding a VLAN
  turns filtering on. Untagged traffic then stops on its other ports
  and on the ports that become tagged, and an address on the bridge
  itself stops answering. The preview warns about it. When that address
  is the one Koll reaches the switch on, the change cuts it
  off, and Apply needs a tick in a box first.
- Only links on the map count. A way between the ends that goes
  through a switch that is not managed is not seen. A redundant link
  where one port is not known is left out, with a warning.
- A wifi link is used when it is between two mesh points, where the
  radio is a bridge port. A station on an access point cannot carry a
  VLAN. A redundant way that goes over one is left out, with a warning.
- With redundant links the VLAN is a loop, and only spanning tree
  keeps a loop from taking the network down. So Koll turns
  spanning tree on, on every bridge the VLAN is on, as part of the same
  change.
- After the change, Koll asks each switch whether spanning tree is
  running. A switch where it is not is reported as failed, since a loop
  without spanning tree is the dangerous case.
- Nothing is removed. A port that is an access port in another VLAN is
  refused, not moved.
- The switch furthest from this machine is written to first, so one
  that is cut off by the change does not take the ones behind it along
  before they have had theirs. An SSID and a network on a VLAN are
  written the same way.
- Apply stops at the first switch that fails. The switches before it
  keep the change.
- Koll does not remember the VLANs it made. It reads them back from
  the devices like everything else.

### Applied means in effect

A device can take a change into its configuration, answer that all went
well, and then fail to put it into effect. So after writing a VLAN or a
VLAN interface, Koll reads the device and looks for the change in
its state. If it is not there, the device is reported as failed, with
what is missing, and the devices after it are not written to. The
configuration and the state of that one device then differ, and its
log says why.

This has happened. An earlier Infix build could not change a bridge
that ran spanning tree and had a VLAN: the kernel refused with
"MST mode can't be changed while VLANs exist", and every later change to
that bridge was stored but not done. That is fixed in Infix since. On a
device with the older software, a second VLAN or an IP network on such a
bridge is reported as failed here, which is the correct answer.

## IP addresses

Select a device to see its addresses. Add one by picking the interface
and typing the address with its prefix length. Press Remove next to one
to take it away.

![A selected device with its addresses, alarms and ports](doc/device.png)

Koll refuses an address that another device or interface already has,
a second interface of the same device in the same network, the network
and broadcast addresses, and an address on a bridge port. Only an
address that is set in the configuration can be removed, not one the
device got from DHCP or by itself. Removing the address Koll reaches
the device on takes an extra tick in a box, since it cuts Koll off.

### A network on a VLAN

New network on a VLAN, in the list of IP networks, puts several switches
on one IP network in one go. Give the VLAN and the network, and tick the
switches, out of those that carry the VLAN. Each gets the next free
address.

On a VLAN filtering bridge the address does not go on a port or on the
bridge. Each switch gets a VLAN interface on top of its bridge, `vlan10`
for VLAN 10, and the bridge itself becomes a tagged member of the VLAN
so that frames reach that interface. A switch that already has an
address in the network keeps it. If one of the switches cannot be done,
nothing is written to any of them.

## A wifi network

New SSID puts one wifi network on several access points. Give the SSID
and the passphrase, and tick the bands and the access points. Every
device with a wifi radio is offered. Each one gets an interface per
band, on the radio that is set to that band, named `wifi0` and up
unless you give a name for the band. A radio that is not set to any
band and has nothing on it is set to the band that is asked for.

The passphrase is put in the keystore of each device, and is not kept
by Koll. For an SSID that a device already has, the passphrase can be
left empty, and the one in use is kept. That is how an SSID gets one
more band: type its name, tick the new band, and preview.

Roaming turns on 802.11k, 802.11r and 802.11v, so that a client moves
between the access points without logging in again. Band steering is
offered when a device has the SSID on 2.4 GHz and on a higher band. It
is the 2.4 GHz interface that steers, so adding 5 GHz to an SSID changes
the 2.4 GHz interface that was there, and the preview says so.

Without a VLAN the new interfaces become ports of the bridge the device
has. With a VLAN they become access ports in it. An uplink is a port
the VLAN is taken to from every access point, through the switches on
the way, the same as a VLAN between two ends. On the uplink port the
VLAN is tagged, or untagged if you say so. The VLAN takes the shortest
way only, so it makes no loop and no spanning tree is turned on. Tick
the redundant links to have it on every way there is, with spanning
tree where that is a loop. Without an uplink the VLAN is only put on
the access points. One access point can be given another VLAN than the
others, in the field on its line.

What Koll will not do is said in the preview, and then nothing can be
applied: a device where the country code for wifi is not set, a radio
that has a station or a mesh point on it, a bridge that filters on VLAN
when no VLAN is given.

The passphrase, the radio and the interfaces are written to a device
as one change. The device furthest from this machine is written to
first, as with a VLAN. That can be an access point, which is then
sending for a moment before the switches on the way carry its VLAN.

One more interface on a radio makes the radio start again, and the
device does not answer until it has. Koll waits up to 90 seconds for
the answer, and as long again for the access point to show with its
SSID, before it calls the device failed and leaves the rest alone.
When every access point has the SSID already, the preview says there
is nothing to change, and it has no Apply button.

It has been run against Infix in QEMU with simulated radios, where a
station got on the new SSID with the passphrase. A machine there has
one radio. Two bands on one device, with roaming and band steering,
has been run on three real access points with two radios each. The
SSID came up on both bands in its VLAN, and clients roamed between the
access points and were steered to 5 GHz.

## Unused ports

Disable unused ports reads every device again and lists the Ethernet
ports that are switched on and have a link alarm. A port whose alarm is
shelved has none and is left on, see [Alarms](#alarms). On a device
without alarms, every port that is on without link is listed. Nothing
is changed until you press the button under the list. The devices are
then read once more, and a port where the link came up in the meantime
is left alone.

A port that is switched off stays dark when something is plugged in.
There is no button to switch ports on again yet. That is done on the
device.

## Alarms

Koll shows the active alarms of every device, from the standard
`ietf-alarms` model.

Infix raises an alarm for every port that is switched on and has no
link. A switch with unused ports therefore always has alarms, until
those ports are switched off, which is what Disable unused ports is for.

A port that is to stay on with nothing in it can be shelved instead,
with the Shelve button on its row in the port table of the device. The
port stays on, and the device puts its link alarm aside. Unshelve takes
it back. Koll keeps these ports in a shelf named `unused-ports` in the
config of the device, for link-down alarms only, so it is saved to
startup like any other change.

A device says when its alarms change, and they then show at once, see
[What is current and what is not](#what-is-current-and-what-is-not).

Koll does not acknowledge or close alarms, and shelves none but the
link alarms of ports.

## Unsaved config

Every time the devices are read, the running config of each is compared
with its startup config. A device where they differ would lose something
on a restart.

Save to startup under Devices saves on every such device, after listing
them. The button in a device's panel saves on that one. The "Save to
startup" tick boxes on the changes Koll makes do the same right away.

An empty container needs care in the comparison. A plain YANG container
only groups things, and a device may have an empty one in running and
not in startup without anything having been changed. Infix does. A
presence container is a setting by being there, such as `ietf-ip:ipv6`
on an interface, which turns IPv6 on with its defaults. The two look the
same in the data, so Koll reads the YANG models from the device, once
per software version, to know which is which. A device that does not
hand its models out at `/yang/` has all its empty containers left out of
the comparison.

## Backup

Backup reads the startup config of every device and downloads them as
one zip, a JSON file per device named after its hostname. The files are
indented, so two backups can be compared with diff. A device that cannot
be read does not stop the others. It is listed in `backup.txt` in the
zip.

The files hold what the device holds: password hashes and, depending on
the device, private keys. Store the zip accordingly.

Restore takes such a zip and writes the files back, to running or to
startup. It first compares the backup with what each device has there
now and shows which devices differ. You pick which of those to restore.
A device is matched to its file by its address as listed in
`backup.txt`, else by its hostname.

Restored to running, the config takes effect at once. Startup is left
alone, so a device that is cut off by the restore gets back what it had
with a restart. Use Save to startup to keep what was restored.

Restored to startup, the device goes on running what it runs and
nothing changes until it restarts. Until then the device shows as not
saved, and Save to startup would write the config it runs over what was
restored.

Either way the devices furthest from this machine are written to
first, so a device that goes away does not take the ones behind it
along before they have had theirs.

## Upgrade

Upgrade installs new software on all devices of one type. Pick the type,
the software file and a canary. Devices are of the same type when they
report the same software compatibility, such as `infix-x86_64`, which is
what decides whether a file fits.

![The upgrade box with type of device, software file and canary](doc/upgrade.png)

1. The canary goes through the whole upgrade alone. It installs the
   file, restarts, and has to come back running the new software. If it
   does not, the upgrade stops and no other device is touched.
2. The others install the file, four at a time. You can pick
   another number. They share the way to this machine, and on a slow
   one fewer at a time is quicker.
3. When all of them have, they are restarted in one go, the ones
   furthest from this machine first.

The order is there so that a device others are reached through does not
go down before they have been told to restart. It comes from the map,
counting links from where this machine is on it. If a device still
answers on its old run afterward, the restart is asked for again.

A device that does not answer is not given up on at once. One on a poor
link drops off the network now and then, so Koll keeps trying for
five minutes and shows that it is waiting. Pick a canary with a good
connection: while Koll waits for the canary, nothing else happens.

Koll sends the file to each device over RESTCONF, in pieces of 512 KiB.
A file can be at most 1 GiB. The devices do not have to reach this
machine, so it works through NAT and with a firewall here. A device
holds the file in memory until it is installed, and needs that much
free.

This takes Infix with the `upload-bundle` operation, from the
2026-12-02 revision of `infix-system`. A device with older software
fetches the file itself over HTTP instead, from this machine on the
address that faces it, on a port opened for the upgrade and under a path
that cannot be guessed. For those a firewall on this machine has to let
the devices in.

Things to know:

- Koll reads the type of device and the version out of the file, when
  the file has them where an Infix bundle does. A file for another type
  is turned away before anything is sent. The version is shown, but an
  upgrade is still judged by the device starting from the slot that was
  written, with the version before and after for you to check.
- One device failing does not hold back the rest. They still restart
  into the new software.
- A running upgrade can be canceled until the devices are restarted,
  which is while the file is sent and installed. No device has then
  changed what it runs. A device that had time to install the file gets
  its boot order put back, so it starts the old software as before. A
  canary that already restarted stays on the new software.
- Once the devices are being restarted it cannot be canceled, and
  there is no rollback.

## Console

Select a device and press Console to get a terminal on it under the map.
Koll logs in over SSH on port 22 with the user and password the
device was logged in to with. One console is open at a time.

![A console on a device, open under the map](doc/console.png)

## How it talks to the devices

| For | Model |
|---|---|
| Neighbors and links | `ieee802-dot1ab-lldp` |
| Ports, state, speed | `ietf-interfaces`, `ieee802-ethernet-interface` |
| IP addresses | `ietf-ip` |
| Alarms | `ietf-alarms` |
| Running and startup config | NMDA datastores, RFC 8527 |
| Bridges, VLANs, VLAN interfaces, wifi, wifi clients, the MAC table | `infix-interfaces` |
| Wifi radios, passphrases | `infix-hardware`, `ietf-keystore` |
| Software and upgrade | `infix-system` |

The rows with `infix-` models are Infix's own, and almost all configuration
goes through them: how a port joins a bridge, how a VLAN is put on it,
how a VLAN gets an interface with an address, and how software is
installed. What Koll can configure without them is an IP address on an
interface, switching a port off, and saving running config to startup.
A device without `infix-interfaces` gets no VLANs set up by
Koll, and one without `infix-system` cannot be upgraded. A device with
the standard `ieee802-dot1q-bridge` model is recognized, but nothing is
written for it yet.

The first five rows are standard models. They should work on any device
that has them, so that it shows up on the map with its ports, addresses
and alarms. This has only been tested on Infix and on the fake devices,
which are made to answer like Infix.

Some of it depends on the Infix version. Finding the whole network from
one device needs an Infix that reports the management address of its
LLDP neighbors. With an older one, each device is added by address.

## Source

    main.go             flags, and starting one of the networks
    internal/restconf   RESTCONF client
    internal/device     reads one device: ports, neighbors, software,
                        alarms, and whether its config is saved
    internal/topology   builds the map from what the devices report
    internal/vlan       the path between two ends and the config along it
    internal/wifi       an SSID on several access points
    internal/project    the devices and the map layout, saved as JSON
    internal/server     the HTTP API for the UI, and everything that
                        acts on several devices at once
    internal/sim        fake devices, for the tests and -sim
    internal/qemu       real Infix virtual machines, for -qemu
    internal/tui        the UI in a terminal, for -tui
    internal/window     the window
    web                 the UI, TypeScript with Cytoscape.js and xterm.js

`make test` runs the tests against the fake devices.

## License

MIT, see [LICENSE](LICENSE).

The UI is set in Geist and Geist Mono, which are built into the binary.
They are under the SIL Open Font License 1.1, see
[github.com/vercel/geist-font](https://github.com/vercel/geist-font).
