# Koll builds to one binary with the web UI inside it.
#
#   make                build ./koll
#   make install        install it, to /usr/local/bin unless PREFIX says otherwise
#   make uninstall      remove what install put there
#   make deb            build a Debian package, koll_<version>_<arch>.deb
#   make test           run the tests
#   make sim            run against real Infix in QEMU, needs INFIX_IMAGE
#   make fakesim        run against built-in fake devices
#   make clean          remove what was built

# Where install puts things. DESTDIR is put in front of it, for
# packaging into a staging directory.
PREFIX  ?= /usr/local
BINDIR  ?= $(PREFIX)/bin
DATADIR ?= $(PREFIX)/share
DESTDIR ?=

INSTALL ?= install

all: koll

web/node_modules: web/package.json
	cd web && npm install
	touch $@

web/dist: web/node_modules web/index.html $(wildcard web/src/*)
	cd web && npm run build
	touch $@

# The version is put in the binary, see VERSION below. It is the one at
# the time of the build: a new tag alone does not build koll again.
koll: web/dist $(shell find . -name "*.go" -not -path "./web/node_modules/*")
	go build -ldflags="-X main.version=$(VERSION)" -o $@ .

install: koll install-data
	$(INSTALL) -d $(DESTDIR)$(BINDIR)
	$(INSTALL) -m 0755 koll $(DESTDIR)$(BINDIR)/koll

# What is installed besides the binary: the entry in the menu of the
# desktop and its icon.
install-data:
	$(INSTALL) -d $(DESTDIR)$(DATADIR)/applications $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps
	$(INSTALL) -m 0644 koll.desktop $(DESTDIR)$(DATADIR)/applications/koll.desktop
	$(INSTALL) -m 0644 web/src/koll.svg $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps/koll.svg

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/koll
	rm -f $(DESTDIR)$(DATADIR)/applications/koll.desktop
	rm -f $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps/koll.svg

# A Debian package, built with dpkg-deb alone. The version, of the
# package and in the binary, is the
# latest tag, and without one the date and commit, which sorts before
# any release. DEB_ARCH builds for another architecture than this one.
VERSION        ?= $(shell v=$$(git describe --tags --match 'v[0-9]*' 2>/dev/null | sed 's/^v//; s/-/+/; s/-/./'); \
                    echo $${v:-0~git$$(git log -1 --format=%cd.%h --date=format:%Y%m%d 2>/dev/null || echo 0)})
DEB_ARCH       ?= $(shell dpkg --print-architecture)
DEB_MAINTAINER ?= $(shell git config user.name) <$(shell git config user.email)>
DEB_ROOT        = build/deb
DEB             = koll_$(VERSION)_$(DEB_ARCH).deb
# How Go names what Debian names.
GOARCH_amd64 = amd64
GOARCH_arm64 = arm64
GOARCH_armhf = arm GOARM=7
GOARCH_i386  = 386
GOARCH_riscv64 = riscv64

deb: web/dist
	@test -n "$(GOARCH_$(DEB_ARCH))" || { echo "no Go architecture known for $(DEB_ARCH)"; exit 1; }
	rm -rf $(DEB_ROOT)
	$(INSTALL) -d $(DEB_ROOT)/DEBIAN $(DEB_ROOT)/usr/bin $(DEB_ROOT)/usr/share/doc/koll
	# Without cgo the binary needs no libc, so the package installs
	# on older releases than the one it was built on.
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH_$(DEB_ARCH)) go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(DEB_ROOT)/usr/bin/koll .
	chmod 0755 $(DEB_ROOT)/usr/bin/koll
	$(MAKE) install-data DESTDIR=$(DEB_ROOT) PREFIX=/usr
	$(INSTALL) -m 0644 LICENSE $(DEB_ROOT)/usr/share/doc/koll/copyright
	printf '%s\n' \
		'Package: koll' \
		'Version: $(VERSION)' \
		'Architecture: $(DEB_ARCH)' \
		'Maintainer: $(DEB_MAINTAINER)' \
		"Installed-Size: $$(du -sk --exclude=DEBIAN $(DEB_ROOT) | cut -f1)" \
		'Section: net' \
		'Priority: optional' \
		'Recommends: chromium | chromium-browser | google-chrome-stable' \
		'Homepage: https://github.com/mattiaswal/koll' \
		'Description: configure a network of RESTCONF devices as one unit' \
		' Koll shows a network of switches as a map, read from the devices over' \
		' RESTCONF and LLDP, and makes changes that span several of them, such as' \
		' a VLAN from one port to another, in one step.' \
		' .' \
		' It is a web server with its UI inside. It shows the UI in a window of its own,' \
		' which needs a browser of the Chromium kind. With -noui it serves the UI' \
		' only, and with -tui it shows it in the terminal.' \
		> $(DEB_ROOT)/DEBIAN/control
	dpkg-deb --root-owner-group --build $(DEB_ROOT) $(DEB)

test: web/dist
	go vet ./...
	go test ./...

# Real Infix in QEMU. INFIX_IMAGE, from the environment, is an Infix
# x86_64 disk image, such as infix-x86_64.qcow2, or the images directory
# of a build. Needs KVM and a host bridge the QEMU bridge helper may
# use, virbr0 unless QEMU_BRIDGE says otherwise.
sim: koll
	@test -n "$(INFIX_IMAGE)" || { \
		echo "INFIX_IMAGE is not set. Point it at an Infix x86_64 disk image:"; \
		echo "  INFIX_IMAGE=/path/to/infix-x86_64.qcow2 make sim"; \
		exit 1; }
	./koll -qemu $(INFIX_IMAGE) $(if $(QEMU_BRIDGE),-qemu-bridge $(QEMU_BRIDGE))

# Built-in fake devices. Starts at once and needs nothing installed.
fakesim: koll
	./koll -sim

clean:
	rm -rf koll web/dist build koll_*.deb

.PHONY: all install install-data uninstall deb test sim fakesim clean
