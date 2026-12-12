GOWORK ?= off
export GOWORK
.PHONY: setup generate check-generated check test build
setup:
	pnpm install --frozen-lockfile
	pnpm exec lefthook install
generate:
	node scripts/generate.mjs
check-generated:
	node scripts/generate.mjs --check
check: check-generated
	test -n "$(STUHELPER_GROUPS_TEST_DSN)"
	node --test koishi/*.test.mjs
	pnpm exec stuhelper-check repository
	pnpm exec stuhelper-check contracts
	node scripts/check-module.mjs
	pnpm exec stuhelper-check docs
	pnpm exec stuhelper-check standards --gates=go-pgxpool,go-sqlc,go-outbox,go-etag --require-l3-cache --require-outbox
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race -count=1 ./...
	go build ./...
	pnpm exec stuhelper-check workflows
test:
	test -n "$(STUHELPER_GROUPS_TEST_DSN)"
	node --test koishi/*.test.mjs
	go test -race -count=1 ./...
build:
	go build ./...
