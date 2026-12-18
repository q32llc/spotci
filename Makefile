.PHONY: test build bootstrap demo-job demo-selfhost demo-queue demo-recovery

test: test-release
	go test -race ./...

build:
	mkdir -p bin
	go build -o bin/controller ./cmd/controller
	go build -o bin/supervisor ./cmd/supervisor
	go build -o bin/console ./cmd/console
	go build -o bin/mcp ./cmd/mcp
	go build -o bin/spotci ./cmd/spotci

bootstrap:
	./scripts/bootstrap.sh

demo-job:
	./scripts/demo-job.sh

demo-selfhost:
	./scripts/demo-selfhost.sh

demo-queue:
	./scripts/demo-queue.sh

.PHONY: test-release release

test-release:
	python3 -m unittest discover -s scripts -p 'test_release*.py' -v
	bash -n scripts/bootstrap.sh scripts/teardown.sh scripts/runtime-settings.sh

# Provide publisher-owned artifact references and an independently secured signing key.
release:
	python3 scripts/release.py pack --output "$(RELEASE_OUTPUT)" --version "$(VERSION)" --revision "$(or $(REVISION),HEAD)" --service-image "$(SERVICE_IMAGE)" --runner-image "$(RUNNER_IMAGE)" --runner-image-id "$(RUNNER_IMAGE_ID)" --signing-key "$(SIGNING_KEY)" $(if $(CONTAINER_HOST_IMAGE),--container-host-image "$(CONTAINER_HOST_IMAGE)") $(if $(CONTAINER_HOST_IMAGE_ID),--container-host-image-id "$(CONTAINER_HOST_IMAGE_ID)")

.PHONY: demo-install
demo-install: test-release
	go test -race ./internal/diagnostics
	python3 scripts/demo-install.py
demo-recovery:
	./scripts/demo-recovery.sh

.PHONY: stage-release
stage-release:
	./scripts/stage-release.sh

.PHONY: demo-sizing
demo-sizing:
	./scripts/demo-sizing.sh

.PHONY: demo-regions
demo-regions:
	./scripts/demo-regions.sh

.PHONY: demo-executors
demo-executors:
	./scripts/demo-executors-github.sh
