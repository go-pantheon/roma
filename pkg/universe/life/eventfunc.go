package life

import (
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/pkg/ownership"
)

type BuiltinEventFuncs struct {
	custom              *eventFuncMap
	secondTickFuncs     []func(ctx Context) error
	secondTickTailFuncs []func(ctx Context) error
	minuteTickFuncs     []func(ctx Context) error
	onCreatedEventFuncs []func(ctx Context) error
	onLoadEventFuncs    []func(ctx Context) error
}

func newBuiltinEventFuncs() *BuiltinEventFuncs {
	return &BuiltinEventFuncs{custom: newCustomEventMap()}
}

func (tf *BuiltinEventFuncs) RegisterSecondTick(f func(ctx Context) error) {
	tf.secondTickFuncs = append(tf.secondTickFuncs, f)
}

// RegisterSecondTickTail appends a callback executed strictly after all regular
// second-tick callbacks (such as storage recovery and notifications) have run.
// Regular callback errors are aggregated and do not suppress tail callbacks
// unless ownership has been fenced.
func (tf *BuiltinEventFuncs) RegisterSecondTickTail(f func(ctx Context) error) {
	tf.secondTickTailFuncs = append(tf.secondTickTailFuncs, f)
}

func (tf *BuiltinEventFuncs) RegisterMinuteTick(f func(ctx Context) error) {
	tf.minuteTickFuncs = append(tf.minuteTickFuncs, f)
}

func (tf *BuiltinEventFuncs) RegisterOnLoadEvent(f func(ctx Context) error) {
	tf.onLoadEventFuncs = append(tf.onLoadEventFuncs, f)
}

func (tf *BuiltinEventFuncs) RegisterOnCreatedEvent(f func(ctx Context) error) {
	tf.onCreatedEventFuncs = append(tf.onCreatedEventFuncs, f)
}

func (tf *BuiltinEventFuncs) RegisterCustomEvent(e WorkerEventType, f eventFunc) {
	tf.custom.put(e, f)
}

func (tf *BuiltinEventFuncs) secondTick(wctx Context) (err error) {
	for _, f := range tf.secondTickFuncs {
		if tickErr := f(wctx); tickErr != nil {
			err = errors.Join(err, tickErr)
		}
	}
	if errors.Is(err, ownership.ErrFenced) {
		return err
	}
	for _, f := range tf.secondTickTailFuncs {
		if tickErr := f(wctx); tickErr != nil {
			err = errors.Join(err, tickErr)
		}
	}

	return err
}

func (tf *BuiltinEventFuncs) minuteTick(wctx Context) (err error) {
	for _, f := range tf.minuteTickFuncs {
		if tickErr := f(wctx); tickErr != nil {
			err = errors.Join(err, tickErr)
		}
	}

	return err
}
