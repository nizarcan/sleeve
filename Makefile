VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
IMAGE ?= ghcr.io/nizarcan/sleeve

.PHONY: build test cover lint dist image clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/sleeve .

test:
	go test -race -count=1 ./...

cover:
	go test -race -cover ./...

lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "run gofmt -w ." && exit 1)
	go vet ./...

# Release tarballs plus dist/bin/<os>_<arch>/sleeve for the image build.
dist:
	rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; name=sleeve_$(VERSION)_$${os}_$${arch}; \
		echo "building $$name"; \
		mkdir -p dist/$$name dist/bin/$${os}_$${arch}; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/bin/$${os}_$${arch}/sleeve . || exit 1; \
		cp dist/bin/$${os}_$${arch}/sleeve README.md LICENSE dist/$$name/; \
		tar -C dist -czf dist/$$name.tar.gz $$name; \
		rm -rf dist/$$name; \
	done
	cd dist && sha256sum *.tar.gz > SHA256SUMS

image: dist
	docker buildx build --platform linux/amd64,linux/arm64 -t $(IMAGE):$(VERSION) .

clean:
	rm -rf bin dist
