
# Image URL to use all building/pushing image targets
IMG ?= vyos-dashboard:latest

# Build manager binary
build: fmt vet
	cd src; go build -o ../bin/dashboard .

# Download dependencies
download:
	cd src; go mod download

# Download dependencies
tidy: download
	cd src; go mod tidy

.PHONY: test
test: tidy
	@echo "Running unit tests..."
	cd src; go test -v ./...

# Run go fmt against code
fmt: tidy
	cd src; go fmt ./...

# Run go vet against code
vet: tidy
	cd src; go vet ./...

# Build the docker image
docker-build:
	docker build . -t ${IMG}

# Push the docker image
docker-push:
	docker push ${IMG}

# Build the OCI image with Podman
podman:
	podman build . -t ${IMG}

# Push the OCI image with Podman
podman-push:
	podman push ${IMG}
