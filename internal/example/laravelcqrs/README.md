# Laravel Go CQRS spike

This nested module compares direct calls with GoBus v1.2.2 in the same
Laravel Go 0.3 application. It does not add a dependency to GoBus core or Flint.

Run from this directory:

```sh
go test -race -count=1 -v ./...
```

- `usecase.go`: `GetPost` reads a DTO; `UpdatePost` changes a post and calls
  the `ScheduleReindex` port. Neither knows about HTTP, queues, or a database
  driver.
- `wiring.go`: the same HTTP and Laravel CLI adapters work with direct
  handlers or with GoBus. The GoBus binding also routes `ReindexPost` to
  its registered handler.
- `wiring_test.go`: both bindings execute identical HTTP authorization and
  validation cases and an actual Laravel console command. Reads and denied or
  invalid commands must not write or schedule work. The fixture identity and
  in-memory store are not production auth or persistence.

Direct wiring is shorter with one caller per use case. The bus enables a
single registration to serve both entry points and lets a nested scenario be
addressed by its DTO without importing its concrete implementation. The
fixture registers a closed set exactly once; GoBus itself currently replaces
duplicate registrations. A production host should reject duplicate mappings
at startup.

This first pass deliberately does not claim transaction or delivery guarantees:
the reindex handler records an in-memory call. The next test must supply real
Laravel Queue and transactional Outbox implementations of the same port,
check commit and rollback with a fresh SQL fixture for every engine, and make
sure delivery choice is not embedded in the use case. Do not use the fixture
as application wiring.
