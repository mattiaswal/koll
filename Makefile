# Koll builds to one binary with the web UI inside it.
#
#   make                build ./koll
#   make install        install it, to /usr/local/bin unless PREFIX says otherwise
#   make uninstall      remove what install put there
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

koll: web/dist $(shell find . -name "*.go" -not -path "./web/node_modules/*")
	go build -o $@ .

install: koll
	$(INSTALL) -d $(DESTDIR)$(BINDIR)
	$(INSTALL) -m 0755 koll $(DESTDIR)$(BINDIR)/koll
	$(INSTALL) -d $(DESTDIR)$(DATADIR)/applications $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps
	$(INSTALL) -m 0644 koll.desktop $(DESTDIR)$(DATADIR)/applications/koll.desktop
	$(INSTALL) -m 0644 koll.svg $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps/koll.svg

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/koll
	rm -f $(DESTDIR)$(DATADIR)/applications/koll.desktop
	rm -f $(DESTDIR)$(DATADIR)/icons/hicolor/scalable/apps/koll.svg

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
	rm -rf koll web/dist

.PHONY: all install uninstall test sim fakesim clean
