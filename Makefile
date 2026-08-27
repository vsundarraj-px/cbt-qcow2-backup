IMAGE ?= ghcr.io/you/cbt-backup:dev
GO    ?= go

.PHONY: all build test lint image tidy verify-qemu

all: build

tidy:
	$(GO) mod tidy

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/cbt-backup ./cmd/cbt-backup

test:
	$(GO) test ./... -race -count=1

lint:
	golangci-lint run ./...

image:
	docker build -t $(IMAGE) .

# The NO_HOLE behaviour this design depends on needs a reasonably modern qemu.
# Checked in the Dockerfile too; this target is for a local dev box.
verify-qemu:
	@qemu-img --version | head -1
	@qemu-img --version | head -n1 | awk '{print $$3}' | awk -F. \
		'{ if ($$1 < 6 || ($$1 == 6 && $$2 < 2)) { print "qemu too old (need >= 6.2)"; exit 1 } }'
	@echo "qemu ok"
