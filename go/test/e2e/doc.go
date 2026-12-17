// Package e2e holds the acceptance runs of ctx-packs. Everything in this
// directory
// is behind the `e2e` build tag so the ordinary `go build ./...` and
// `go vet ./...` stay docker-free; run it with
//
//	go test -tags=e2e -count=1 -timeout 15m ./test/e2e/
//
// (documented in docs/cli.md, Packs section). The tests need a reachable Docker
// daemon and the Postgres image (locally built `pgvector-timescaledb:pg18`,
// override with CTX_TEST_PG_IMAGE).
package e2e
