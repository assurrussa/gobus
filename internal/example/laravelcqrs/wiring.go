package proof

import (
	"context"
	"errors"
	"net/http"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/assurrussa/gobus"
)

type (
	Get    func(context.Context, GetPost) (PostView, error)
	Update func(context.Context, UpdatePost) error
)

func WithBus(get GetPostHandler, update UpdatePostHandler) (Get, Update) {
	bus := gobus.New()
	bus.RegisterResult(get)
	bus.Register(reindexHandler{update.Index})
	update.Index = func(ctx context.Context, msg ReindexPost) error { return bus.Dispatch(ctx, msg) }
	bus.Register(update)
	return func(ctx context.Context, q GetPost) (PostView, error) { return bus.DispatchResult[PostView](ctx, q) },
		func(ctx context.Context, c UpdatePost) error { return bus.Dispatch(ctx, c) }
}

func Direct(get GetPostHandler, update UpdatePostHandler) (Get, Update) {
	return get.Execute, update.Execute
}

type Actor func(*web.Request) string

func HTTP(get Get, update Update, actor Actor) laravel.Routes {
	return laravel.Routes{API: func(r *routing.Router, _ *config.Config) {
		r.Get("/posts/{id}", func(req *web.Request) *web.Response {
			who := actor(req)
			if who == "" {
				return web.Abort(401)
			}
			post, err := get(req, GetPost{Actor: who, ID: req.PathValue("id")})
			if err != nil {
				return failure(err)
			}
			return web.JSON(post)
		})
		r.Patch("/posts/{id}", func(req *web.Request) *web.Response {
			who := actor(req)
			if who == "" {
				return web.Abort(401)
			}
			form, err := req.JSON[struct {
				Title string `json:"title"`
			}]()
			if err != nil {
				return web.Abort(400)
			}
			if err := update(req, UpdatePost{Actor: who, ID: req.PathValue("id"), Title: form.Title}); err != nil {
				return failure(err)
			}
			return web.JSON(nil).WithStatus(204)
		})
	}}
}

func failure(err error) *web.Response {
	switch {
	case errors.Is(err, ErrForbidden):
		return web.Abort(http.StatusForbidden)
	case errors.Is(err, ErrNotFound):
		return web.Abort(http.StatusNotFound)
	case errors.Is(err, ErrTitle):
		return web.Abort(http.StatusUnprocessableEntity)
	default:
		return web.Fail(err)
	}
}

type reindexHandler struct{ run ScheduleReindex }

func (h reindexHandler) Execute(ctx context.Context, msg ReindexPost) error { return h.run(ctx, msg) }

type UpdatePostCommand struct{ Update Update }

func (UpdatePostCommand) Name() string        { return "proof:post-update" }
func (UpdatePostCommand) Description() string { return "Update the fixture post" }
func (c UpdatePostCommand) Run(ctx context.Context, _ *console.Console) error {
	return c.Update(ctx, UpdatePost{ID: "one", Actor: "owner", Title: "CLI"})
}
