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

## Compare queue delivery

`delivery_test.go` substitutes the same reindex port with Laravel Queue or the
existing Laravel-native Outbox producer. The case verifies visibility before commit, persistence after commit, and
completion by both actual workers. On rollback Laravel never enqueues; Outbox
rolls back the row already written in the transaction. Both workers call the same reindex operation. No
external notifications, brokers, or changes to Flint are involved.

SQLite uses a fresh file by default. To also run PostgreSQL and MySQL, set
`PROOF_POSTGRES` and `PROOF_MYSQL` to URLs for empty, disposable loopback
databases named `cqrs_probe`. Use fresh databases for each run:
these tests create and populate their own tables. The two modes have different
tests inside the same database and never use tables from another application.

This is a small comparison, not a production adapter. Retries and partial
failures after a remote broker accepts a message are outside the spike.
