.PHONY: test build bootstrap demo-job demo-selfhost demo-queue

test:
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

.PHONY: demo-executors
demo-executors:
	./scripts/demo-executors.sh
