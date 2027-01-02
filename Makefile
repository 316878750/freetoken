.PHONY: build test vet tidy run migrate seed genkey smoke dev-db docker-up docker-down

BINARY := bin/freetoken

build:
	go build -o $(BINARY) ./cmd/freetoken

test:
	go test ./... -timeout 15m

vet:
	go vet ./...

tidy:
	go mod tidy

run:
	go run ./cmd/freetoken serve

migrate:
	go run ./cmd/freetoken migrate

seed:
	go run ./cmd/freetoken seed

genkey:
	go run ./cmd/freetoken genkey

smoke:
	./scripts/smoke.sh

dev-db:
	go run ./cmd/devdb

docker-up:
	docker compose up --build

docker-down:
	docker compose down
