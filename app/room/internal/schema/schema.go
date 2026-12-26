package schema

import (
	"context"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
)

func Verify(ctx context.Context, c *conf.Data) error {
	m := c.GetMongo()
	return mongoschema.Verify(ctx, m.GetSource(), m.GetDatabase())
}
