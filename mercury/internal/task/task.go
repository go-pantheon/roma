package task

import (
	"log/slog"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/go-pantheon/roma/gen/app/codec"
	"github.com/go-pantheon/roma/mercury/internal/core"
)

const (
	TypeCommon = Type(iota)
	TypeLogin
	TypeHeartbeat
)

type Type int64

type Taskable interface {
	Receiver

	Type() Type
	CSPacket() *clipkt.Packet
	RouteID(ctx core.Worker) (int64, error)
}

type Receiver interface {
	Receive(ctx core.Worker, sc *clipkt.Packet) (err error)
}

func LogCS(logger *slog.Logger, uid int64, p *clipkt.Packet) {
	logger = logger.With("uid", uid, "index", p.Index, "mod", p.Mod, "seq", p.Seq, "route", p.RouteId)
	if p.FragId != 0 {
		logger.Info("[REQU]", "frag", p.FragId, "frag_index", p.FragIndex, "frag_count", p.FragCount)
		return
	}
	switch climod.ModuleID(p.Mod) {
	case climod.ModuleID_Guild:
		logger.Info("[REQU]", "binary_len", len(p.Data))
		return
	case climod.ModuleID_Announcement:
		logger.Info("[REQU]", "notice_len", len(p.Data))
		return
	}
	if cs, err := codec.UnmarshalCS(p.Mod, p.Seq, p.Data); err != nil {
		logger.Error("[REQU]", "error", err)
	} else {
		logger.Info("[REQU]", "body", cs)
	}
}

func LogSC(logger *slog.Logger, uid int64, p *clipkt.Packet) {
	logger = logger.With("uid", uid, "index", p.Index, "mod", p.Mod, "seq", p.Seq, "oid", p.Obj)
	switch climod.ModuleID(p.Mod) {
	case climod.ModuleID_Announcement:
		logger.Info("[PUSH]", "notice_len", len(p.Data))
		return
	case climod.ModuleID_Guild:
		logger.Info("[RESP]", "route", p.RouteId, "binary_len", len(p.Data))
		return
	}
	var tag string

	if codec.IsPushSC(climod.ModuleID(p.Mod), p.Seq) {
		tag = "[PUSH]"
	} else {
		tag = "[RESP]"
	}

	if sc, err := codec.UnmarshalSC(p.Mod, p.Seq, p.Data); err != nil {
		logger.Error(tag, "error", err)
	} else {
		logger.Info(tag, "body", sc)
	}
}
