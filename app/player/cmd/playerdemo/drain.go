package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	drainUID1        = int64(17)
	drainUID2        = int64(18)
	drainDemoBudget  = 5 * time.Second
	drainShortBudget = 20 * time.Millisecond
)

type drainPlayer struct {
	id        int64
	boot      string
	entered   chan struct{}
	enterOnce sync.Once
	allow     <-chan struct{}
	err       error
	releases  atomic.Int32
}

func (p *drainPlayer) ID() int64 { return p.id }

func (p *drainPlayer) Token() ownership.Token {
	return ownership.Token{Epoch: 1, BootID: p.boot, ActivationID: strconv.FormatInt(p.id, 10)}
}

func (*drainPlayer) Valid() bool                { return true }
func (*drainPlayer) UnsafeObject() any          { return nil }
func (*drainPlayer) Save(context.Context) error { return nil }

func (p *drainPlayer) Release(ctx context.Context) error {
	p.releases.Add(1)
	p.enterOnce.Do(func() { close(p.entered) })
	select {
	case <-p.allow:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func drainGateContext(ctx context.Context, uid int64) context.Context {
	id := strconv.FormatInt(uid, 10)
	return xcontext.AppendToServerContext(ctx, xcontext.CtxStatus, "1", xcontext.CtxUID, id, xcontext.CtxOID, id)
}

func waitChannel(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type drainNode struct {
	*localNode
	retiredSignal chan struct{}
	once          sync.Once
}

func (n *drainNode) Retire() {
	n.localNode.Retire()
	n.once.Do(func() { close(n.retiredSignal) })
}

func runDrainDemo(ctx context.Context, out io.Writer) error {
	demoCtx, cancel := context.WithTimeout(ctx, drainDemoBudget)
	defer cancel()

	node := &drainNode{localNode: newLocalNode("drain"), retiredSignal: make(chan struct{})}
	firstErr := errors.New("player 17 release failed")
	unknownErr := fmt.Errorf("player 18 release: %w", ownership.ErrUnknown)

	allowCh1, allowCh2 := make(chan struct{}), make(chan struct{})
	allow1 := sync.OnceFunc(func() { close(allowCh1) })
	allow2 := sync.OnceFunc(func() { close(allowCh2) })

	p1 := &drainPlayer{id: drainUID1, boot: node.BootID(), entered: make(chan struct{}), allow: allowCh1, err: firstErr}
	p2 := &drainPlayer{id: drainUID2, boot: node.BootID(), entered: make(chan struct{}), allow: allowCh2, err: unknownErr}

	mgr, _ := life.NewManager(slog.Default(), node, nil, life.NewContext, func(_ context.Context, id int64, _ bool) (life.Persistent, bool, error) {
		switch id {
		case drainUID1:
			return p1, false, nil
		case drainUID2:
			return p2, false, nil
		default:
			return nil, false, ownership.ErrMissing
		}
	})

	stopDone := make(chan struct{})
	var initialErr error
	stopStarted := false
	defer func() {
		allow1()
		allow2()
		if stopStarted {
			<-stopDone
		} else {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), drainDemoBudget)
			_ = mgr.Stop(cleanupCtx)
			cleanupCancel()
		}
	}()

	s1, err := mgr.Connect(drainGateContext(demoCtx, drainUID1), drainUID1, nil)
	if err != nil {
		return err
	}
	defer s1.Close()

	s2, err := mgr.Connect(drainGateContext(demoCtx, drainUID2), drainUID2, nil)
	if err != nil {
		return err
	}
	defer s2.Close()

	if err := checkDrainReport(mgr.DrainReport(), nil, 0, 2, false); err != nil {
		return fmt.Errorf("停机前排空报告异常：%w", err)
	}

	stopStarted = true
	go func() {
		defer close(stopDone)
		initialErr = mgr.Stop(demoCtx)
	}()

	if err := waitBothEntered(demoCtx, p1.entered, p2.entered); err != nil {
		return err
	}

	allow1()
	if err := checkMidDrain(demoCtx, mgr, node, firstErr, out); err != nil {
		return err
	}

	allow2()
	if err := waitChannel(demoCtx, stopDone); err != nil {
		return err
	}
	return finishDrainDemo(demoCtx, mgr, node.localNode, p1, p2, firstErr, initialErr, out)
}

func waitBothEntered(ctx context.Context, first, second <-chan struct{}) error {
	if err := waitChannel(ctx, first); err != nil {
		return err
	}
	return waitChannel(ctx, second)
}

func checkDrainReport(got life.DrainReport, wantFirst error, wantUnknown, wantPending int, wantComplete bool) error {
	firstOK := (wantFirst == nil && got.First == nil) || (wantFirst != nil && errors.Is(got.First, wantFirst))
	if !firstOK || got.Unknown != wantUnknown || got.Pending != wantPending || got.Complete != wantComplete {
		return fmt.Errorf("%+v", got)
	}
	return nil
}

func checkMidDrain(ctx context.Context, mgr *life.Manager, node *drainNode, firstErr error, out io.Writer) error {
	if err := waitChannel(ctx, node.retiredSignal); err != nil {
		return err
	}
	if err := checkDrainReport(mgr.DrainReport(), firstErr, 0, 1, false); err != nil {
		return fmt.Errorf("首名玩家退场后报告异常：%w", err)
	}

	shortCtx, shortCancel := context.WithTimeout(ctx, drainShortBudget)
	shortErr := mgr.Stop(shortCtx)
	shortCancel()
	if !errors.Is(shortErr, context.DeadlineExceeded) {
		return fmt.Errorf("短超时停机应返回 DeadlineExceeded，实际：%w", shortErr)
	}
	afterTimeout := mgr.DrainReport()
	if err := checkDrainReport(afterTimeout, firstErr, 0, 1, false); err != nil {
		return fmt.Errorf("短超时后排空报告异常：%w", err)
	}
	_, err := fmt.Fprintf(out, "首错为 %v，超时仍有 %d 人未退出。\n", afterTimeout.First, afterTimeout.Pending)
	return err
}

func finishDrainDemo(
	ctx context.Context,
	mgr *life.Manager,
	node *localNode,
	p1, p2 *drainPlayer,
	firstErr, initialErr error,
	out io.Writer,
) error {
	finalErr := mgr.Stop(ctx)
	repeatErr := mgr.Stop(ctx)
	if !errors.Is(initialErr, firstErr) || !errors.Is(finalErr, firstErr) || !errors.Is(repeatErr, firstErr) {
		return fmt.Errorf("排空结束返回错误异常：initial=%w final=%w repeat=%w", initialErr, finalErr, repeatErr)
	}

	final := mgr.DrainReport()
	if node.Valid() {
		return errors.New("排空失败后节点仍在服务")
	}
	if err := checkDrainReport(final, firstErr, 1, 0, true); err != nil {
		return fmt.Errorf("排空完成后报告异常：%w", err)
	}
	if p1.releases.Load() != 1 || p2.releases.Load() != 1 {
		return fmt.Errorf("释放次数异常：p1=%d p2=%d", p1.releases.Load(), p2.releases.Load())
	}

	_, err := fmt.Fprintf(out, "首错保持不变，排空完成，未决 %d 人。\n", final.Unknown)
	return err
}
