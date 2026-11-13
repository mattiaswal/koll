all: koll

web/node_modules: web/package.json
	cd web && npm install
	touch $@

web/dist: web/node_modules web/index.html $(wildcard web/src/*)
	cd web && npm run build
	touch $@

koll: web/dist $(shell find . -name "*.go" -not -path "./web/node_modules/*")
	go build -o $@ .

test: web/dist
	go vet ./...
	go test ./...

# An unpacked Infix x86_64 release, with bzImage and rootfs.squashfs.
INFIX_IMAGE ?= $(HOME)/src/github.com/kernelkit/infix/infix-x86_64

# Real Infix in QEMU. Needs KVM and a host bridge the QEMU bridge helper
# may use, virbr0 unless QEMU_BRIDGE says otherwise.
sim: koll
	./koll -qemu $(INFIX_IMAGE) $(if $(QEMU_BRIDGE),-qemu-bridge $(QEMU_BRIDGE))

# Built-in fake devices. Starts at once and needs nothing installed.
fakesim: koll
	./koll -sim

clean:
	rm -rf koll web/dist

.PHONY: all test sim fakesim clean
