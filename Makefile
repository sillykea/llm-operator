VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: test lint vuln crd samples manifests build image

test:
	go test -race ./...

lint:
	test -z "$$(gofmt -l .)" && go vet ./...
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

crd:
	go run ./cmd/llm-operator -print-crd > config/crd/llmdeployments.yaml

samples:
	python3 hack/check-samples.py

manifests:
	kubeconform -strict -summary -skip CustomResourceDefinition,Kustomization -ignore-filename-pattern samples config/

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/llm-operator ./cmd/llm-operator

image:
	docker build --build-arg VERSION=$(VERSION) -t llm-operator .
