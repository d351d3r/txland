.PHONY: build test demo clean

build:
	mkdir -p dist
	blood build --release -o dist/txland
	blood build txland.wasm_escrow_commit --target wasm32-unknown-unknown --emit cdylib --release --opt z -o dist/escrow_core.wasm
	cd courier && go build -o ../dist/txland-courier .

test:
	blood lint
	blood check
	blood test
	node --test wasm-host/escrow_wasm_test.mjs
	cd courier && go vet ./... && go test -v -race ./...

demo: build
	bash examples/swarm-demo.sh

clean:
	rm -rf dist
