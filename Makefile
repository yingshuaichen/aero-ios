BINARY := bin/aero-ios
VERSION ?= 0.3.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build build-cmio test test-race clean

all: build build-cmio

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/aero-ios

build-cmio:
	./scripts/build-cmio-universal.sh --output bin/aero-ios-cmio

test:
	go test ./...

test-race:
	go test -race ./...

clean:
	rm -rf bin
