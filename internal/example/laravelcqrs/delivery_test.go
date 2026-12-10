package proof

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
)

type sqlPosts struct{}

func (sqlPosts) Read(ctx context.Context, id string) (Post, error) {
	result, err := db.Table("proof_posts").WhereEq("id", id).First[struct{ ID, Owner, Title string }](ctx)
	return Post{ID: result.ID, Owner: result.Owner, Title: result.Title}, err
}
func (sqlPosts) Save(ctx context.Context, p Post) error {
	_, err := db.Table("proof_posts").WhereEq("id", p.ID).Update(ctx, db.Values{"title": p.Title})
	return err
}

type queuedReindex struct{ ID string }

func (q queuedReindex) Handle(ctx context.Context) error {
	return db.Table("proof_reindexed").Insert(ctx, db.Values{"id": q.ID})
}

const reindexJobName = "proof.reindex"

type outboxReindex struct{ outbox.DefaultJob }

func (outboxReindex) Name() string { return reindexJobName }
func (outboxReindex) Handle(ctx context.Context, raw string) error {
	var m ReindexPost
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return err
	}
	return (queuedReindex{m.ID}).Handle(ctx)
}

func TestRealQueueAndTransactionalOutbox(t *testing.T) {
	for _, fixture := range []struct {
		name, env string
		driver    db.Driver
	}{
		{"sqlite", "", sqlite.Driver}, {"postgres", "PROOF_POSTGRES", postgres.Driver}, {"mysql", "PROOF_MYSQL", mysql.Driver},
	} {
		t.Run(fixture.name, func(t *testing.T) {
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
			client := laraveltest.New(t, laravel.Options{Drivers: []db.Driver{fixture.driver}, Jobs: []any{queuedReindex{}}, Migrations: []db.Migration{{Name: "proof_create_queue_tables", Run: queue.CreateTables}}},
				laraveltest.Env(map[string]string{"DATABASE_URL": dsn, "QUEUE_CONNECTION": "database"}))
			client.Command("migrate --force").AssertSuccessful()
			ctx := client.Context()
			writer := db.From(ctx)
			if err := writer.Schema().Create(ctx, "proof_posts", func(b *db.Blueprint) { b.String("id"); b.String("owner"); b.String("title") }); err != nil {
				t.Fatal(err)
			}
			if err := writer.Schema().Create(ctx, "proof_reindexed", func(b *db.Blueprint) { b.String("id") }); err != nil {
				t.Fatal(err)
			}
			jobs := sqloutbox.JobsTable
			tables := pg.TableNames{Jobs: jobs, FailedJobs: "proof_failed", Idempotency: "proof_idempotency", Replays: "proof_replays"}
			if fixture.name == "postgres" {
				if err := pgmigrate.ApplyEmbeddedLayout(ctx, writer.Pool(), tables, "proof_outbox_migrations"); err != nil {
					t.Fatal(err)
				}
			} else if err := sqloutbox.Migrate(ctx, fixture.name, writer.Pool()); err != nil {
				t.Fatal(err)
			}
			producer, err := laraveloutbox.NewProducer(writer, jobs)
			if err != nil {
				t.Fatal(err)
			}
			modes := []struct {
				name, table string
				schedule    ScheduleReindex
			}{
				{"laravel", "jobs", func(ctx context.Context, m ReindexPost) error {
					_, err := queue.OnQueue("cqrs_probe").Dispatch(ctx, queuedReindex{m.ID})
					return err
				}},
				{"outbox", jobs, func(ctx context.Context, m ReindexPost) error {
					payload, err := json.Marshal(m)
					if err != nil {
						return err
					}
					_, err = producer.Put(ctx, reindexJobName, string(payload), time.Now())
					return err
				}},
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					id := mode.name
					if err := db.Table("proof_posts").Insert(ctx, db.Values{"id": id, "owner": "owner", "title": "before"}); err != nil {
						t.Fatal(err)
					}
					store := sqlPosts{}
					_, update := WithBus(GetPostHandler{Posts: store}, UpdatePostHandler{Posts: store, Index: mode.schedule})
					queryCount := func(ctx context.Context, expect int) {
						t.Helper()
						count, err := db.Table(mode.table).Count(ctx)
						if err != nil || count != expect {
							t.Fatalf("expected %d %s jobs, got %d: %v", expect, mode.name, count, err)
						}
					}
					rollback := errors.New("test rollback")
					cmd := UpdatePost{ID: id, Actor: "owner", Title: "after"}
					err := db.Transaction(ctx, func(tx context.Context) error {
						if err := update(tx, cmd); err != nil {
							return err
						}
						// Outbox writes on this transaction immediately; Laravel Queue defers.
						expect := 0
						if mode.name == "outbox" {
							expect = 1
						}
						count, err := db.Table(mode.table).Count(tx)
						if err != nil || count != expect {
							return fmt.Errorf("expected %d uncommitted jobs, got %d: %v", expect, count, err)
						}
						return rollback
					})
					if !errors.Is(err, rollback) {
						t.Fatalf("rollback: %v", err)
					}
					queryCount(ctx, 0)
					p, err := store.Read(ctx, id)
					if err != nil || p.Title != "before" {
						t.Fatalf("rollback did not restore post: %v %v", p, err)
					}
					if err := db.Transaction(ctx, func(tx context.Context) error { return update(tx, cmd) }); err != nil {
						t.Fatal(err)
					}
					queryCount(ctx, 1)
					p, err = store.Read(ctx, id)
					if err != nil || p.Title != "after" {
						t.Fatalf("commit did not save post: %v %v", p, err)
					}
					if mode.name == "laravel" {
						client.Command("queue:work --queue=cqrs_probe --stop-when-empty").AssertSuccessful()
						queryCount(ctx, 0)
						indexed, err := db.Table("proof_reindexed").WhereEq("id", id).Exists(ctx)
						if err != nil || !indexed {
							t.Fatalf("worker didn't call reindex: %v", err)
						}
					} else {
						var worker *outbox.Service
						if fixture.name == "postgres" {
							runtime, err := pgruntime.Open(ctx, pgruntime.Config{DSN: dsn, Tables: tables, Workers: 1, IdleTime: 100 * time.Millisecond})
							if err != nil {
								t.Fatal(err)
							}
							t.Cleanup(func() { _ = runtime.Close() })
							worker = runtime.Service()
						} else {
							runtime, err := sqloutbox.New(fixture.name, writer.Pool())
							if err != nil {
								t.Fatal(err)
							}
							worker = runtime.Worker
						}
						if err := worker.RegisterJobs(outboxReindex{}); err != nil {
							t.Fatal(err)
						}
						run, stop := context.WithCancel(ctx)
						done := make(chan error, 1)
						go func() { done <- worker.Run(run) }()
						defer func() { stop(); <-done }()
						until := time.Now().Add(10 * time.Second)
						for {
							indexed, err := db.Table("proof_reindexed").WhereEq("id", id).Exists(ctx)
							if err != nil {
								t.Fatal(err)
							}
							count, err := db.Table(jobs).Count(ctx)
							if err != nil {
								t.Fatal(err)
							}
							if indexed && count == 0 {
								break
							}
							if time.Now().After(until) {
								t.Fatalf("worker did not complete stored reindex: indexed=%t, jobs=%d", indexed, count)
							}
							time.Sleep(25 * time.Millisecond)
						}
					}
				})
			}
		})
	}
}
