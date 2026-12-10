package proof_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/assurrussa/gouploads/backends/sqloutbox"
	laraveloutbox "github.com/assurrussa/laravel-go-uploads/drivers/outbox"
	pg "github.com/assurrussa/outbox/backends/pgsql"
	pgmigrate "github.com/assurrussa/outbox/backends/pgsql/migrator"
	pgruntime "github.com/assurrussa/outbox/backends/pgsql/runtime"
	"github.com/assurrussa/outbox/outbox"
	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"

	proof "github.com/assurrussa/gobus/internal/example/laravelcqrs"
)

type sqlPosts struct{}

func (sqlPosts) Read(ctx context.Context, id string) (proof.Post, error) {
	result, err := db.Table("proof_posts").WhereEq("id", id).First[struct{ ID, Owner, Title string }](ctx)
	return proof.Post{ID: result.ID, Owner: result.Owner, Title: result.Title}, err
}

func (sqlPosts) Save(ctx context.Context, p proof.Post) error {
	_, err := db.Table("proof_posts").WhereEq("id", p.ID).Update(ctx, db.Values{"title": p.Title})
	return err
}

type queuedReindex struct {
	ID string `json:"id"`
}

func (q queuedReindex) Handle(ctx context.Context) error {
	return db.Table("proof_reindexed").Insert(ctx, db.Values{"id": q.ID})
}

const reindexJobName = "proof.reindex"

type outboxReindex struct{ outbox.DefaultJob }

func (outboxReindex) Name() string { return reindexJobName }
func (outboxReindex) Handle(ctx context.Context, raw string) error {
	var m queuedReindex
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return err
	}
	return m.Handle(ctx)
}

const (
	postgresName = "postgres"
	probeOwner   = "owner"
	nativeMode   = "laravel"
	outboxMode   = "outbox"
)

type sqlFixture struct {
	name, env string
	driver    db.Driver
}

type deliveryFixture struct {
	client      *laraveltest.Client
	writer      *db.DB
	dsn, engine string
	tables      pg.TableNames
}

type deliveryMode struct {
	name, table string
	schedule    proof.ScheduleReindex
}

func TestRealQueueAndTransactionalOutbox(t *testing.T) {
	for _, fixture := range []sqlFixture{
		{"sqlite", "", sqlite.Driver}, {postgresName, "PROOF_POSTGRES", postgres.Driver}, {"mysql", "PROOF_MYSQL", mysql.Driver},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			f := prepareDelivery(t, fixture)
			for _, mode := range f.modes(t) {
				t.Run(mode.name, func(t *testing.T) { f.verify(t, mode) })
			}
		})
	}
}

func prepareDelivery(t *testing.T, fixture sqlFixture) deliveryFixture {
	t.Helper()
	dsn := "sqlite:" + filepath.Join(t.TempDir(), "proof.sqlite")
	if fixture.env != "" {
		dsn = os.Getenv(fixture.env)
		if dsn == "" {
			t.Skip("supply an isolated database")
		}
		address, err := url.Parse(dsn)
		if err != nil || address.Hostname() != "127.0.0.1" || address.Path != "/cqrs_probe" {
			t.Fatal("requires a dedicated disposable loopback cqrs_probe database")
		}
	}
	client := laraveltest.New(t, laravel.Options{
		Drivers:    []db.Driver{fixture.driver},
		Jobs:       []any{queuedReindex{}},
		Migrations: []db.Migration{{Name: "proof_create_queue_tables", Run: queue.CreateTables}},
	}, laraveltest.Env(map[string]string{"DATABASE_URL": dsn, "QUEUE_CONNECTION": "database"}))
	client.Command("migrate --force").AssertSuccessful()
	ctx := client.Context()
	writer := db.From(ctx)
	if err := writer.Schema().Create(ctx, "proof_posts", func(b *db.Blueprint) {
		b.String("id")
		b.String("owner")
		b.String("title")
	}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Schema().Create(ctx, "proof_reindexed", func(b *db.Blueprint) { b.String("id") }); err != nil {
		t.Fatal(err)
	}
	tables := pg.TableNames{
		Jobs: sqloutbox.JobsTable, FailedJobs: "proof_failed", Idempotency: "proof_idempotency", Replays: "proof_replays",
	}
	switch fixture.name {
	case postgresName:
		if err := pgmigrate.ApplyEmbeddedLayout(ctx, writer.Pool(), tables, "proof_outbox_migrations"); err != nil {
			t.Fatal(err)
		}
	default:
		if err := sqloutbox.Migrate(ctx, fixture.name, writer.Pool()); err != nil {
			t.Fatal(err)
		}
	}
	return deliveryFixture{client, writer, dsn, fixture.name, tables}
}

func (f deliveryFixture) modes(t *testing.T) []deliveryMode {
	t.Helper()
	producer, err := laraveloutbox.NewProducer(f.writer, f.tables.Jobs)
	if err != nil {
		t.Fatal(err)
	}
	return []deliveryMode{
		{nativeMode, "jobs", func(ctx context.Context, m proof.ReindexPost) error {
			_, err := queue.OnQueue("cqrs_probe").Dispatch(ctx, queuedReindex(m))
			return err
		}},
		{outboxMode, f.tables.Jobs, func(ctx context.Context, m proof.ReindexPost) error {
			payload, err := json.Marshal(queuedReindex(m))
			if err != nil {
				return err
			}
			_, err = producer.Put(ctx, reindexJobName, string(payload), time.Now())
			return err
		}},
	}
}

func (f deliveryFixture) verify(t *testing.T, mode deliveryMode) {
	t.Helper()
	ctx := f.client.Context()
	id := mode.name
	if err := db.Table("proof_posts").Insert(ctx, db.Values{"id": id, "owner": probeOwner, "title": "before"}); err != nil {
		t.Fatal(err)
	}
	store := sqlPosts{}
	_, update := proof.WithBus(proof.GetPostHandler{Posts: store}, proof.UpdatePostHandler{Posts: store, Index: mode.schedule})
	cmd := proof.UpdatePost{ID: id, Actor: probeOwner, Title: "after"}
	rollback := errors.New("test rollback")
	err := db.Transaction(ctx, func(tx context.Context) error {
		if err := update(tx, cmd); err != nil {
			return err
		}
		// Outbox writes on this transaction immediately; Laravel Queue defers.
		expect := 0
		if mode.name == outboxMode {
			expect = 1
		}
		count, err := db.Table(mode.table).Count(tx)
		if err != nil {
			return err
		}
		if count != expect {
			return fmt.Errorf("expected %d uncommitted jobs, got %d", expect, count)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("rollback: %v", err)
	}
	check := func(expect int, title string) {
		t.Helper()
		requireJobs(t, ctx, mode.table, expect)
		p, err := store.Read(ctx, id)
		if err != nil || p.Title != title {
			t.Fatalf("expected title %q, got %v: %v", title, p, err)
		}
	}
	check(0, "before")
	if err := db.Transaction(ctx, func(tx context.Context) error { return update(tx, cmd) }); err != nil {
		t.Fatal(err)
	}
	check(1, "after")
	if mode.name == nativeMode {
		f.client.Command("queue:work --queue=cqrs_probe --stop-when-empty").AssertSuccessful()
		requireJobs(t, ctx, mode.table, 0)
		indexed, err := db.Table("proof_reindexed").WhereEq("id", id).Exists(ctx)
		if err != nil || !indexed {
			t.Fatalf("worker didn't call reindex: %v", err)
		}
		return
	}
	f.runOutbox(t, id)
}

func requireJobs(t *testing.T, ctx context.Context, table string, expect int) {
	t.Helper()
	count, err := db.Table(table).Count(ctx)
	if err != nil || count != expect {
		t.Fatalf("expected %d %s jobs, got %d: %v", expect, table, count, err)
	}
}

func (f deliveryFixture) outbox(t *testing.T) *outbox.Service {
	t.Helper()
	ctx := f.client.Context()
	if f.engine != postgresName {
		runtime, err := sqloutbox.New(f.engine, f.writer.Pool())
		if err != nil {
			t.Fatal(err)
		}
		return runtime.Worker
	}
	runtime, err := pgruntime.Open(ctx, pgruntime.Config{
		DSN: f.dsn, Tables: f.tables, Workers: 1, IdleTime: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Error(err)
		}
	})
	return runtime.Service()
}

func (f deliveryFixture) runOutbox(t *testing.T, id string) {
	t.Helper()
	ctx := f.client.Context()
	worker := f.outbox(t)
	if err := worker.RegisterJobs(outboxReindex{}); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.Run(run) }()
	defer func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	until := time.Now().Add(10 * time.Second)
	for {
		indexed, err := db.Table("proof_reindexed").WhereEq("id", id).Exists(ctx)
		if err != nil {
			t.Fatal(err)
		}
		count, err := db.Table(f.tables.Jobs).Count(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if indexed && count == 0 {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("worker did not complete stored reindex: indexed=%t, jobs=%d", indexed, count)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
