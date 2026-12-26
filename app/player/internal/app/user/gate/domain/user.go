package domain

import (
	"context"

	"github.com/go-pantheon/roma/pkg/ownership"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type UserRepo interface {
	Acquire(context.Context, int64, bson.M) (ownership.Token, bson.Raw, error)
	Save(context.Context, int64, ownership.Token, int64, bson.M) error
	Release(context.Context, int64, ownership.Token, int64) error
	Valid(ownership.Token) bool
}

type UserDomain struct{ UserRepo }

func NewUserDomain(repo UserRepo) *UserDomain { return &UserDomain{UserRepo: repo} }
