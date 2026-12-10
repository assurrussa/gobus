package proof_test

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/web"

	proof "github.com/assurrussa/gobus/internal/example/laravelcqrs"
)

const fixturePost = "one"

type mem struct {
	p     proof.Post
	saves int
}

func (m *mem) Read(_ context.Context, id string) (proof.Post, error) {
	if m.p.ID != id {
		return proof.Post{}, proof.ErrNotFound
	}
	return m.p, nil
}
func (m *mem) Save(_ context.Context, p proof.Post) error { m.saves++; m.p = p; return nil }
func TestUseCaseParityFromLaravelAndCLI(t *testing.T) {
	for _, mode := range []struct {
		name string
		wire func(proof.GetPostHandler, proof.UpdatePostHandler) (proof.Get, proof.Update)
	}{{"direct", proof.Direct}, {"gobus", proof.WithBus}} {
		t.Run(mode.name, func(t *testing.T) {
			db := &mem{p: proof.Post{ID: fixturePost, Owner: probeOwner, Title: "Original"}}
			var scheduled []proof.ReindexPost
			record := func(_ context.Context, r proof.ReindexPost) error {
				scheduled = append(scheduled, r)
				return nil
			}
			get, update := mode.wire(proof.GetPostHandler{Posts: db}, proof.UpdatePostHandler{Posts: db, Index: record})
			// Synthetic identity at the transport boundary; never a production auth mechanism.
			actor := func(r *web.Request) string { return r.Header.Get("X-Fixture-Actor") }
			app, err := laravel.New(laravel.Options{
				Routes:   proof.HTTP(get, update, actor),
				Commands: []laravel.Command{proof.UpdatePostCommand{Update: update}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			request := func(method, actor, body string, want int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), method, "http://localhost/api/posts/one", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json")
				req.Header.Set("X-Fixture-Actor", actor)
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				if w.Code != want {
					t.Fatalf("%s %s: expected %d got %d (%s)", method, actor, want, w.Code, w.Body.String())
				}
				return w
			}
			request("GET", "", "", 401)
			request("GET", "wrong", "", 403)
			if !strings.Contains(request("GET", probeOwner, "", 200).Body.String(), "Original") {
				t.Fatal("wrong DTO")
			}
			request("PATCH", "wrong", `{"title":"forged"}`, 403)
			request("PATCH", probeOwner, `{"title":" "}`, 422)
			if db.saves != 0 || len(scheduled) != 0 {
				t.Fatal("read or rejected operation changed state")
			}
			request("PATCH", probeOwner, `{"title":"HTTP"}`, 204)
			if err := app.Call(t.Context(), console.New(strings.NewReader(""), io.Discard, io.Discard), "proof:post-update"); err != nil {
				t.Fatal(err)
			}
			changed, err := get(app.Context(t.Context()), proof.GetPost{Actor: probeOwner, ID: fixturePost})
			if err != nil || changed.Title != "CLI" || db.saves != 2 || len(scheduled) != 2 || scheduled[0].ID != fixturePost {
				t.Fatalf("state mismatch %v, %v", changed, err)
			}
		})
	}
}
