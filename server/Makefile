GO ?= go
BIN ?= bin

.PHONY: all build test run tidy clean docker-cpu docker-cuda

all: test build

build:
	CGO_ENABLED=0 $(GO) build -o $(BIN)/mineru-api.exe ./cmd/mineru-api
	CGO_ENABLED=0 $(GO) build -o $(BIN)/parse-cli.exe ./cmd/parse-cli

# Real inference backend build (requires llama.cpp shared libraries, see README)
build-llama:
	CGO_ENABLED=0 $(GO) build -tags llamacpp -o $(BIN)/mineru-api.exe ./cmd/mineru-api
	CGO_ENABLED=0 $(GO) build -tags llamacpp -o $(BIN)/parse-cli.exe ./cmd/parse-cli

gen-testdata:
	$(GO) run ./tools/gen-testdata testdata

smoke:
	./scripts/smoke-test.sh

test:
	$(GO) test ./...

# Real inference backend (requires llama.cpp shared libraries, see README): make run-llama
run:
	MU_MODEL_BACKEND=mock $(GO) run ./cmd/mineru-api

run-llama:
	$(GO) run -tags llamacpp ./cmd/mineru-api

tidy:
	$(GO) mod tidy

clean:
	rm -rf $(BIN) dist

docker-cpu:
	docker build -f deploy/docker/Dockerfile.cpu -t mineru-api:cpu ../..

docker-cuda:
	docker build -f deploy/docker/Dockerfile.cuda -t mineru-api:cuda ../..
