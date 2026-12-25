package logging

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/gen/app/codec"
	jsoniter "github.com/json-iterator/go"
)

func Req(ctx context.Context, logger *slog.Logger, p xnet.TunnelMessage, filter func(mod, seq int32) bool) {
	if !profile.IsDev() {
		return
	}

	if !filter(p.GetMod(), p.GetSeq()) {
		return
	}

	var (
		mod = p.GetMod()
		seq = p.GetSeq()
		cs  = p.GetData()
		err error
	)

	body, cserr := codec.UnmarshalCS(mod, seq, cs)
	if cserr != nil {
		err = errors.Join(err, cserr)
	}

	str, jsonerr := jsoniter.MarshalToString(body)
	if jsonerr != nil {
		err = errors.Join(err, jsonerr)
	}

	msg := "[REQU]"
	logger = logger.With("uid", xcontext.UIDOrZero(ctx), "index", p.GetIndex(), "mod", mod, "seq", seq, "oid", p.GetObj())

	if err != nil {
		logger.DebugContext(ctx, msg, "error", err)
	} else {
		logger.DebugContext(ctx, msg, "body", str)
	}
}
