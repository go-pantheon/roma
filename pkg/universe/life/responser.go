package life

import (
	"github.com/go-pantheon/fabrica-net/xnet"
	"google.golang.org/protobuf/proto"
)

type SendFunc = func(msg xnet.TunnelMessage) error

type Responsive interface {
	Push(mod int32, seq int32, obj int64, sc proto.Message) error
	Reply(msg xnet.TunnelMessage) error
}

type BuildTunnelResponseFunc = func(mod int32, seq int32, obj int64, msg proto.Message) (xnet.TunnelMessage, error)

// Each stream owns its sender. Queued events retain their original sender.
type Responser struct {
	send  SendFunc
	build BuildTunnelResponseFunc
}

func NewResponser(send SendFunc, build BuildTunnelResponseFunc) *Responser {
	return &Responser{send: send, build: build}
}

func (r *Responser) Reply(msg xnet.TunnelMessage) error { return r.send(msg) }
func (r *Responser) Push(mod, seq int32, obj int64, sc proto.Message) error {
	msg, err := r.build(mod, seq, obj, sc)
	if err != nil {
		return err
	}
	return r.send(msg)
}
