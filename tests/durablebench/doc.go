// Package durablebench measures what a durable persister commit costs, for
// design document 20261202-durable-state-commits.md (issue #3470).
//
// It is its own Go module on purpose: it opens badger and SQLite with options
// that conduit-commons v0.13.1 does not expose, so it needs them as direct
// dependencies, and the engine module must not grow them for a benchmark.
//
// Run: go test -run '^$' -bench . -benchtime 300x -count 3 .
package durablebench
