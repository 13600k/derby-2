VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: ui build test linux
ui: ## build the web UI into web/dist
	cd web && npm ci --no-audit --no-fund && rm -rf dist/assets dist/index.html dist/icon.svg && npm run build
build: ui ## build for this computer
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/derby2 ./cmd/derby2
linux: ui ## build for the container
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/linux/derby2 ./cmd/derby2
test:
	go vet ./... && go test -race ./... && cd web && npm run check
