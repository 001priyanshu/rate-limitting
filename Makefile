.PHONY: help tidy build run test test-e2e vet fmt up down logs clean

help:
	@echo "make tidy   - go mod tidy"
	@echo "make build  - build server binary into ./bin/"
	@echo "make run    - run locally (requires local postgres + redis)"
	@echo "make test   - run unit tests"
	@echo "make test-e2e - run end-to-end API tests (requires running stack)"
	@echo "make vet    - go vet"
	@echo "make fmt    - gofmt"
	@echo "make up     - docker compose up -d --build"
	@echo "make down   - docker compose down -v"
	@echo "make logs   - docker compose logs -f app"

tidy:
	go mod tidy

build:
	CGO_ENABLED=0 go build -o bin/server ./cmd/server

run:
	go run ./cmd/server

test:
	go test ./...

test-e2e:
	bash scripts/test_api.sh

vet:
	go vet ./...

fmt:
	gofmt -s -w .

up:
	docker compose up -d --build

down:
	docker compose down -v

logs:
	docker compose logs -f app

clean:
	rm -rf bin
