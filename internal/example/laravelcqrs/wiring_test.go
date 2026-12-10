package proof

import (
	"context"
	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/web"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

type mem struct {
	p     Post
	saves int
}

func (m *mem) Read(_ context.Context, id string) (Post, error) {
	if m.p.ID != id {
		return Post{}, ErrNotFound
	}
	return m.p, nil
}
func (m *mem) Save(_ context.Context, p Post) error { m.saves++; m.p = p; return nil }
func TestUseCaseParityFromLaravelAndCLI(t *testing.T) {
	for _, mode := range []struct {
		name string
		wire func(GetPostHandler, UpdatePostHandler) (Get, Update)
	}{{"direct", Direct}, {"gobus", WithBus}} {
		t.Run(mode.name, func(t *testing.T) {
			db := &mem{p: Post{ID: "one", Owner: "owner", Title: "Original"}}
			var scheduled []ReindexPost
			get, update := mode.wire(GetPostHandler{Posts: db}, UpdatePostHandler{Posts: db, Index: func(_ context.Context, r ReindexPost) error { scheduled = append(scheduled, r); return nil }})
			// Synthetic identity at the transport boundary; never a production auth mechanism.
			app, err := laravel.New(laravel.Options{Routes: HTTP(get, update, func(r *web.Request) string { return r.Header.Get("X-Fixture-Actor") }), Commands: []laravel.Command{UpdatePostCommand{update}}})
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			request := func(method, actor, body string, want int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(method, "http://localhost/api/posts/one", strings.NewReader(body))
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
			if !strings.Contains(request("GET", "owner", "", 200).Body.String(), "Original") {
				t.Fatal("wrong DTO")
			}
			request("PATCH", "wrong", `{"title":"forged"}`, 403)
			request("PATCH", "owner", `{"title":" "}`, 422)
			if db.saves != 0 || len(scheduled) != 0 {
				t.Fatal("read or rejected operation changed state")
			}
			request("PATCH", "owner", `{"title":"HTTP"}`, 204)
			if err := app.Call(t.Context(), console.New(strings.NewReader(""), io.Discard, io.Discard), "proof:post-update"); err != nil {
				t.Fatal(err)
			}
			changed, err := get(app.Context(t.Context()), GetPost{Actor: "owner", ID: "one"})
			if err != nil || changed.Title != "CLI" || db.saves != 2 || len(scheduled) != 2 || scheduled[0].ID != "one" {
				t.Fatalf("state mismatch %v, %v", changed, err)
			}
		})
	}
}
