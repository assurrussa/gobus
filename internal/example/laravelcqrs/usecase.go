package proof

import (
	"context"
	"errors"
	"strings"
)

var (
	ErrForbidden = errors.New("post is not visible to this actor")
	ErrNotFound  = errors.New("post not found")
	ErrTitle     = errors.New("title required")
)

type (
	Post       struct{ ID, Owner, Title string }
	GetPost    struct{ Actor, ID string }
	UpdatePost struct{ Actor, ID, Title string }
	PostView   struct{ ID, Title string }
	Reader     interface {
		Read(ctx context.Context, id string) (Post, error)
	}
	Store interface {
		Reader
		Save(ctx context.Context, post Post) error
	}
	ReindexPost     struct{ ID string }
	ScheduleReindex func(context.Context, ReindexPost) error
	GetPostHandler  struct{ Posts Reader }
)

func (h GetPostHandler) Execute(ctx context.Context, q GetPost) (PostView, error) {
	post, err := h.Posts.Read(ctx, q.ID)
	if err != nil {
		return PostView{}, err
	}
	if post.Owner != q.Actor {
		return PostView{}, ErrForbidden
	}
	return PostView{ID: post.ID, Title: post.Title}, nil
}

type UpdatePostHandler struct {
	Posts Store
	Index ScheduleReindex
}

func (h UpdatePostHandler) Execute(ctx context.Context, c UpdatePost) error {
	post, err := h.Posts.Read(ctx, c.ID)
	if err != nil {
		return err
	}
	if post.Owner != c.Actor {
		return ErrForbidden
	}
	title := strings.TrimSpace(c.Title)
	if title == "" {
		return ErrTitle
	}
	post.Title = title
	if err := h.Posts.Save(ctx, post); err != nil {
		return err
	}
	return h.Index(ctx, ReindexPost{ID: post.ID})
}
