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

sim: koll
	./koll -sim

clean:
	rm -rf koll web/dist

.PHONY: all test sim clean
