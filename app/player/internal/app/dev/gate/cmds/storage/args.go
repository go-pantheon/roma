package storage

import (
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/util/maths/i64"
	"github.com/go-pantheon/roma/pkg/util/maths/u64"
)

func parsePositiveIDAmount(rawID, rawAmount, idLabel string) (int64, uint64, *climsg.SCDevExecute) {
	id, err := i64.ToI64(rawID)
	if err != nil || id <= 0 {
		sc := &climsg.SCDevExecute{
			Code: climsg.SCDevExecute_ErrArgFormat,
		}
		if err != nil {
			sc.Message = life.ErrorMessagef(err, "%s=%d", idLabel, id)
		} else {
			sc.Message = life.Message("%s=%d", idLabel, id)
		}

		return 0, 0, sc
	}

	count, err := u64.ToU64(rawAmount)
	if err != nil || count == 0 {
		sc := &climsg.SCDevExecute{
			Code: climsg.SCDevExecute_ErrArgFormat,
		}
		if err != nil {
			sc.Message = life.ErrorMessagef(err, "count=%d", count)
		} else {
			sc.Message = life.Message("count=%d", count)
		}

		return 0, 0, sc
	}

	return id, count, nil
}
