package schema

import (
	"context"

	"github.com/go-pantheon/roma/app/room/internal/conf"
	"github.com/go-pantheon/roma/pkg/data/mongoschema"
	"github.com/go-pantheon/roma/pkg/startup"
)

func Verify(ctx context.Context, c *conf.Data) error {
	target, err := startup.StorageTargetFromEnv()
	if err != nil {
		return err
	}
	return VerifyForTarget(ctx, c, target)
}

// VerifyForTarget verifies the Room MongoDB database, privileges, indexes, and
// collection UUIDs against an explicit logical-server target.
func VerifyForTarget(ctx context.Context, c *conf.Data, target startup.StorageTarget) error {
	m := c.GetMongo()
	return mongoschema.VerifyForTarget(ctx, m.GetSource(), m.GetDatabase(), mongoschema.TargetFromStorage(target))
}
