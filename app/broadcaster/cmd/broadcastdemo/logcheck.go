package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/roma/app/broadcaster/internal/server"
	push "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	result "github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	logBroadcastTopic = "gate.broadcast.message"
	logReqColorMarker = "blue-secret-color-9418"
	logReqBodyMarker  = "SECRET_DEMO_PAYLOAD_9417"
	logErrMarker      = "SECRET_REDIS_REFUSED_9419"
	logPanicMarker    = "SECRET_PANIC_TOKEN_9420"
	logUIDOK          = int64(9410701)
	logUIDReject      = int64(9410702)
	logUIDMissing     = int64(9410703)
	logUIDUnknown     = int64(9410704)
	logSID            = int64(9410799)
	logVerifiedLine   = "广播日志脱敏核对通过"
)

var logForbiddenMarkers = []string{
	logReqColorMarker,
	logReqBodyMarker,
	logErrMarker,
	logPanicMarker,
	"9410701",
	"9410702",
	"9410703",
	"9410704",
	"9410799",
	"goroutine ",
	"logcheck.go",
	"panicRedis",
	"server request",
	"panic recovered",
}

type capturedLog struct {
	level   slog.Level
	message string
	attrs   map[string]slog.Value
	dups    []string
	groups  []string
}

type wantLog struct {
	role      string
	transport string
	operation string
	result    string
}

// logCapture records every slog entry without filtering so demo assertions
// inspect the exact raw records emitted by the real HTTP and gRPC servers.
type logCapture struct {
	mu      sync.Mutex
	records []capturedLog
	raw     bytes.Buffer
}

func newLogCapture() *logCapture {
	return &logCapture{}
}

func (c *logCapture) logger() *slog.Logger {
	text := slog.NewTextHandler(&c.raw, &slog.HandlerOptions{Level: slog.Level(-100)})
	return slog.New(&unfilteredCaptureHandler{capture: c, next: text})
}

func (c *logCapture) snapshot() ([]capturedLog, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.records), c.raw.String()
}

func (c *logCapture) expect(want []wantLog, forbidden []string) error {
	records, raw := c.snapshot()
	if len(records) != len(want) {
		return fmt.Errorf("日志条数 %d，预期 %d", len(records), len(want))
	}
	if len(want) > 0 && strings.TrimSpace(raw) == "" {
		return errors.New("未捕获到原始日志输出")
	}
	for i, exp := range want {
		if err := validateLogRecord(records[i], exp); err != nil {
			return fmt.Errorf("第 %d 条日志不合法：%w", i+1, err)
		}
	}
	for _, marker := range forbidden {
		if strings.Contains(raw, marker) {
			return fmt.Errorf("原始日志泄露敏感标记 %q", marker)
		}
	}
	return nil
}

type unfilteredCaptureHandler struct {
	capture *logCapture
	next    slog.Handler
	prefix  []slog.Attr
	groups  []string
}

func (*unfilteredCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *unfilteredCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value)
	var dups []string
	recordAttr := func(a slog.Attr) bool {
		if a.Equal(slog.Attr{}) {
			return true
		}
		if _, exists := attrs[a.Key]; exists {
			dups = append(dups, a.Key)
		}
		attrs[a.Key] = a.Value.Resolve()
		return true
	}
	for _, a := range h.prefix {
		recordAttr(a)
	}
	r.Attrs(recordAttr)

	h.capture.mu.Lock()
	h.capture.records = append(h.capture.records, capturedLog{
		level:   r.Level,
		message: r.Message,
		attrs:   attrs,
		dups:    dups,
		groups:  slices.Clone(h.groups),
	})
	err := h.next.Handle(ctx, r)
	h.capture.mu.Unlock()
	return err
}

func (h *unfilteredCaptureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.prefix)+len(attrs))
	merged = append(merged, h.prefix...)
	merged = append(merged, attrs...)
	return &unfilteredCaptureHandler{
		capture: h.capture,
		next:    h.next.WithAttrs(attrs),
		prefix:  merged,
		groups:  slices.Clone(h.groups),
	}
}

func (h *unfilteredCaptureHandler) WithGroup(name string) slog.Handler {
	groups := append(slices.Clone(h.groups), name)
	return &unfilteredCaptureHandler{
		capture: h.capture,
		next:    h.next.WithGroup(name),
		prefix:  slices.Clone(h.prefix),
		groups:  groups,
	}
}

func validateLogRecord(rec capturedLog, want wantLog) error {
	if rec.message != "broadcast request" {
		return fmt.Errorf("message=%q，预期 %q", rec.message, "broadcast request")
	}
	if len(rec.groups) != 0 {
		return fmt.Errorf("包含未允许分组 %v", rec.groups)
	}
	if len(rec.dups) != 0 {
		return fmt.Errorf("包含重复属性 %v", rec.dups)
	}
	if len(rec.attrs) != 5 {
		return fmt.Errorf("属性数量 %d，预期 5", len(rec.attrs))
	}
	if err := checkLogLevel(rec.level, want.result); err != nil {
		return err
	}
	if err := checkStringEnum(rec.attrs, "role", want.role, []string{"server", "client"}); err != nil {
		return err
	}
	if err := checkStringEnum(rec.attrs, "transport", want.transport, []string{"http", "grpc"}); err != nil {
		return err
	}
	if err := checkStringEnum(rec.attrs, "operation", want.operation, []string{"Push", "Multicast", "Broadcast", "unknown"}); err != nil {
		return err
	}
	if err := checkStringEnum(rec.attrs, "result", want.result, []string{"ok", "error", "panic"}); err != nil {
		return err
	}
	dur, ok := rec.attrs["duration"]
	if !ok || dur.Kind() != slog.KindDuration || dur.Duration() < 0 {
		return fmt.Errorf("duration 属性非法：%v", dur)
	}
	return nil
}

func checkLogLevel(level slog.Level, wantResult string) error {
	wantLevel := slog.LevelError
	if wantResult == "ok" {
		wantLevel = slog.LevelInfo
	}
	if level != wantLevel {
		return fmt.Errorf("level=%s，预期 %s", level, wantLevel)
	}
	return nil
}

func checkStringEnum(attrs map[string]slog.Value, key, want string, allowed []string) error {
	val, ok := attrs[key]
	if !ok || val.Kind() != slog.KindString {
		return fmt.Errorf("属性 %q 缺失或非字符串", key)
	}
	got := val.String()
	if !slices.Contains(allowed, got) {
		return fmt.Errorf("属性 %q=%q 不在固定枚举内", key, got)
	}
	if got != want {
		return fmt.Errorf("属性 %q=%q，预期 %q", key, got, want)
	}
	return nil
}

// panicRedis injects a single panic only at the external Redis adapter boundary.
type panicRedis struct {
	redis.UniversalClient
	mu       sync.Mutex
	panicMsg string
}

func (r *panicRedis) armPanic(msg string) {
	r.mu.Lock()
	r.panicMsg = msg
	r.mu.Unlock()
}

func (r *panicRedis) Pipeline() redis.Pipeliner {
	r.mu.Lock()
	msg := r.panicMsg
	r.panicMsg = ""
	r.mu.Unlock()
	if msg != "" {
		panic(msg)
	}
	return r.UniversalClient.Pipeline()
}

func sensitiveBodies() []*push.PushBody {
	return []*push.PushBody{{Mod: 1, Seq: 1, DataVersion: 1, Data: []byte(logReqBodyMarker)}}
}

func routeKeyFor(color string, uid int64) string {
	return routetable.Key("janus.gate.interface", color, uid)
}

func checkBroadcastLogs(ctx context.Context, out io.Writer) error {
	p := &proxy{
		batch: 1,
		values: map[string]string{
			routeKeyFor(logReqColorMarker, logUIDOK):      "A",
			routeKeyFor(logReqColorMarker, logUIDReject):  "C",
			routeKeyFor(logReqColorMarker, logUIDUnknown): "B",
		},
		inbox: map[string]chan string{
			"A":               make(chan string, 16),
			"B":               make(chan string, 16),
			logBroadcastTopic: make(chan string, 16),
		},
		reject:      "C",
		rejectReply: "-ERR " + logErrMarker + "\r\n",
	}

	err := p.exchange(ctx, func(client redis.UniversalClient) error {
		adapter := &panicRedis{UniversalClient: client}
		return withPublishers(ctx, adapter, "127.0.0.1", func(e endpoints) error {
			wantHTTP, err := exerciseHTTPLogs(ctx, e, p, adapter)
			if err != nil {
				return err
			}
			wantGRPC, err := exerciseGRPCLogs(ctx, e, p, adapter, wantHTTP)
			if err != nil {
				return err
			}
			return verifyDrainNoLogs(ctx, e, wantHTTP, wantGRPC)
		})
	})
	if err != nil {
		return err
	}
	if err := verifyLogCheckPublishes(p); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, logVerifiedLine)
	return err
}

func postJSON(ctx context.Context, url string, msg proto.Message, wantStatus int) (string, error) {
	raw, err := protojson.Marshal(msg)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return "", err
	}
	if resp.StatusCode != wantStatus {
		return "", fmt.Errorf("HTTP %s 返回 %d，预期 %d", url, resp.StatusCode, wantStatus)
	}
	return string(body), nil
}

func assertInflightZero(e endpoints) error {
	if got := e.gate.Status().Inflight; got != 0 {
		return fmt.Errorf("请求结束后在途计数为 %d，预期 0", got)
	}
	return nil
}

func assertPublishDelta(p *proxy, before, wantDelta int) error {
	got := p.publishCount() - before
	if got != wantDelta {
		return fmt.Errorf("实际 PUBLISH 增量 %d，预期 %d", got, wantDelta)
	}
	return nil
}

func exerciseHTTPLogs(ctx context.Context, e endpoints, p *proxy, adapter *panicRedis) ([]wantLog, error) {
	bodies := sensitiveBodies()
	wantHTTP := make([]wantLog, 0, 7)
	checkStep := func(op, res string, pubBefore, pubDelta int) error {
		wantHTTP = append(wantHTTP, wantLog{role: "server", transport: "http", operation: op, result: res})
		return errors.Join(
			assertPublishDelta(p, pubBefore, pubDelta),
			assertInflightZero(e),
			e.httpLogs.expect(wantHTTP, logForbiddenMarkers),
			e.grpcLogs.expect(nil, logForbiddenMarkers),
		)
	}

	// 1. Success: Push, Multicast, Broadcast.
	pubBefore := p.publishCount()
	if _, err := postJSON(ctx, e.web+"/push", &push.PushRequest{Uid: logUIDOK, Color: logReqColorMarker, Bodies: bodies}, http.StatusOK); err != nil {
		return nil, err
	}
	if err := checkStep("Push", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	if _, err := postJSON(ctx, e.web+"/multicast", &push.MulticastRequest{Uids: []int64{logUIDOK, logUIDMissing}, Color: logReqColorMarker, Bodies: bodies}, http.StatusOK); err != nil {
		return nil, err
	}
	if err := checkStep("Multicast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	if _, err := postJSON(ctx, e.web+"/broadcast", &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}, http.StatusOK); err != nil {
		return nil, err
	}
	if err := checkStep("Broadcast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	// 2. Business rejection (Redis refused).
	pubBefore = p.publishCount()
	body, err := postJSON(ctx, e.web+"/push", &push.PushRequest{Uid: logUIDReject, Color: logReqColorMarker, Bodies: bodies}, http.StatusInternalServerError)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(body, "DB_FAILED") || !strings.Contains(body, logErrMarker) {
		return nil, fmt.Errorf("HTTP 业务拒绝回执语义异常：%q", body)
	}
	if err := checkStep("Push", "error", pubBefore, 1); err != nil {
		return nil, err
	}

	// 3. Unknown outcome (lost reply, no retry).
	p.setFault(1, "publish")
	pubBefore = p.publishCount()
	body, err = postJSON(ctx, e.web+"/broadcast", &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}, http.StatusInternalServerError)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(body, "DB_FAILED") || !strings.Contains(body, "publish outcome unknown") {
		return nil, fmt.Errorf("HTTP 未知结果回执语义异常：%q", body)
	}
	if err := checkStep("Broadcast", "error", pubBefore, 1); err != nil {
		return nil, err
	}

	// 4. Panic recovery + post-panic normal request.
	p.setFault(1, "")
	adapter.armPanic(logPanicMarker)
	pubBefore = p.publishCount()
	body, err = postJSON(ctx, e.web+"/broadcast", &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}, http.StatusInternalServerError)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(body, "UNKNOWN") || !strings.Contains(body, recovery.ErrUnknownRequest.Message) || strings.Contains(body, logPanicMarker) {
		return nil, fmt.Errorf("HTTP panic 恢复回执异常：%q", body)
	}
	if err := checkStep("Broadcast", "panic", pubBefore, 0); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	if _, err := postJSON(ctx, e.web+"/broadcast", &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}, http.StatusOK); err != nil {
		return nil, err
	}
	if err := checkStep("Broadcast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	return wantHTTP, nil
}

func exerciseGRPCLogs(ctx context.Context, e endpoints, p *proxy, adapter *panicRedis, wantHTTP []wantLog) ([]wantLog, error) {
	bodies := sensitiveBodies()
	wantGRPC := make([]wantLog, 0, 8)
	checkStep := func(op, res string, pubBefore, pubDelta int) error {
		wantGRPC = append(wantGRPC, wantLog{role: "server", transport: "grpc", operation: op, result: res})
		return errors.Join(
			assertPublishDelta(p, pubBefore, pubDelta),
			assertInflightZero(e),
			e.grpcLogs.expect(wantGRPC, logForbiddenMarkers),
			e.httpLogs.expect(wantHTTP, logForbiddenMarkers),
		)
	}

	// 1. Success: Push, Multicast (with trailer), Broadcast.
	pubBefore := p.publishCount()
	if _, err := e.rpc.Push(ctx, &push.PushRequest{Uid: logUIDOK, Color: logReqColorMarker, Bodies: bodies}); err != nil {
		return nil, err
	}
	if err := checkStep("Push", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	var trailer metadata.MD
	if _, err := e.rpc.Multicast(ctx, &push.MulticastRequest{Uids: []int64{logUIDOK, logUIDMissing}, Color: logReqColorMarker, Bodies: bodies}, grpc.Trailer(&trailer)); err != nil {
		return nil, err
	}
	report, parseErr := result.Parse(trailer, 2, nil)
	if parseErr != nil || report != (result.Report{Missing: 1, Confirmed: 1}) {
		return nil, fmt.Errorf("gRPC 成功多播尾部报告异常：report=%v err=%w", report, parseErr)
	}
	if err := checkStep("Multicast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	if _, err := e.rpc.Broadcast(ctx, &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}); err != nil {
		return nil, err
	}
	if err := checkStep("Broadcast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	// 2. Business rejection: Multicast preserves error semantics and gRPC trailer.
	p.setFault(2, "")
	pubBefore = p.publishCount()
	trailer = nil
	_, rpcErr := e.rpc.Multicast(ctx, &push.MulticastRequest{Uids: []int64{logUIDOK, logUIDReject, logUIDMissing}, Color: logReqColorMarker, Bodies: bodies}, grpc.Trailer(&trailer))
	if err := checkBusinessError(rpcErr, logErrMarker); err != nil {
		return nil, err
	}
	report, parseErr = result.Parse(trailer, 3, rpcErr)
	if errors.Is(parseErr, result.ErrUnavailable) || report != (result.Report{Missing: 1, Confirmed: 1, Rejected: 1}) {
		return nil, fmt.Errorf("gRPC 业务拒绝多播尾部报告异常：report=%v err=%w", report, parseErr)
	}
	if err := checkStep("Multicast", "error", pubBefore, 2); err != nil {
		return nil, err
	}

	// 3. Unknown outcome (lost reply, no retry): Push and Multicast.
	p.setFault(1, "publish")
	pubBefore = p.publishCount()
	_, rpcErr = e.rpc.Push(ctx, &push.PushRequest{Uid: logUIDOK, Color: logReqColorMarker, Bodies: bodies})
	if err := checkBusinessError(rpcErr, "publish outcome unknown"); err != nil {
		return nil, err
	}
	if err := checkStep("Push", "error", pubBefore, 1); err != nil {
		return nil, err
	}

	p.setFault(2, "publish")
	pubBefore = p.publishCount()
	trailer = nil
	_, rpcErr = e.rpc.Multicast(ctx, &push.MulticastRequest{Uids: []int64{logUIDOK, logUIDUnknown, logUIDMissing}, Color: logReqColorMarker, Bodies: bodies}, grpc.Trailer(&trailer))
	if err := checkBusinessError(rpcErr, ""); err != nil {
		return nil, err
	}
	report, parseErr = result.Parse(trailer, 3, rpcErr)
	if errors.Is(parseErr, result.ErrUnavailable) || report != (result.Report{Missing: 1, Confirmed: 1, Unknown: 1}) {
		return nil, fmt.Errorf("gRPC 未知结果多播尾部报告异常：report=%v err=%w", report, parseErr)
	}
	if err := checkStep("Multicast", "error", pubBefore, 2); err != nil {
		return nil, err
	}

	// 4. Panic recovery + post-panic normal request.
	p.setFault(1, "")
	adapter.armPanic(logPanicMarker)
	pubBefore = p.publishCount()
	_, rpcErr = e.rpc.Broadcast(ctx, &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies})
	if err := checkPanicError(rpcErr); err != nil {
		return nil, err
	}
	if err := checkStep("Broadcast", "panic", pubBefore, 0); err != nil {
		return nil, err
	}

	pubBefore = p.publishCount()
	if _, err := e.rpc.Broadcast(ctx, &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: bodies}); err != nil {
		return nil, err
	}
	if err := checkStep("Broadcast", "ok", pubBefore, 1); err != nil {
		return nil, err
	}

	return wantGRPC, nil
}

func checkBusinessError(err error, wantSubstr string) error {
	if err == nil {
		return errors.New("预期 gRPC 业务错误，实际返回成功")
	}
	if status.Code(err) != codes.Internal {
		return fmt.Errorf("gRPC 业务错误码 %s，预期 %s", status.Code(err), codes.Internal)
	}
	ke := kerrors.FromError(err)
	if ke.Reason != "DB_FAILED" || (wantSubstr != "" && !strings.Contains(ke.Message, wantSubstr)) {
		return fmt.Errorf("gRPC 业务错误语义异常：reason=%q message=%q", ke.Reason, ke.Message)
	}
	return nil
}

func checkPanicError(err error) error {
	if err == nil {
		return errors.New("预期 gRPC panic 恢复错误，实际返回成功")
	}
	if status.Code(err) != codes.Internal {
		return fmt.Errorf("gRPC panic 错误码 %s，预期 %s", status.Code(err), codes.Internal)
	}
	ke := kerrors.FromError(err)
	if !errors.Is(ke, recovery.ErrUnknownRequest) || strings.Contains(err.Error(), logPanicMarker) {
		return fmt.Errorf("gRPC panic 恢复错误异常：%w", err)
	}
	return nil
}

func verifyDrainNoLogs(ctx context.Context, e endpoints, wantHTTP, wantGRPC []wantLog) error {
	e.gate.BeginDrain()
	_, httpErr := postJSON(ctx, e.web+"/broadcast", &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: sensitiveBodies()}, http.StatusServiceUnavailable)
	_, grpcErr := e.rpc.Broadcast(ctx, &push.BroadcastRequest{Color: logReqColorMarker, Sid: logSID, Bodies: sensitiveBodies()})
	if status.Code(grpcErr) != codes.Unavailable {
		return fmt.Errorf("排空期间 gRPC 返回 %s，预期 %s", status.Code(grpcErr), codes.Unavailable)
	}
	if err := errors.Join(httpErr, server.WaitDrain(ctx, e.gate)); err != nil {
		return err
	}
	if st := e.gate.Status(); st.State != "drained" || st.Inflight != 0 {
		return fmt.Errorf("排空状态异常：%+v", st)
	}
	return errors.Join(
		e.httpLogs.expect(wantHTTP, logForbiddenMarkers),
		e.grpcLogs.expect(wantGRPC, logForbiddenMarkers),
	)
}

func verifyLogCheckPublishes(p *proxy) error {
	errReply := "-ERR " + logErrMarker + "\r\n"
	want := []struct{ topic, reply string }{
		// HTTP: Push ok, Multicast ok, Broadcast ok, Push reject, Broadcast unknown, Broadcast recovery ok.
		{"A", accepted},
		{"A", accepted},
		{logBroadcastTopic, accepted},
		{"C", errReply},
		{logBroadcastTopic, ""},
		{logBroadcastTopic, accepted},
		// gRPC: Push ok, Multicast ok, Broadcast ok, Multicast reject (A, C), Push unknown, Multicast unknown (A, B), Broadcast recovery ok.
		{"A", accepted},
		{"A", accepted},
		{logBroadcastTopic, accepted},
		{"A", accepted},
		{"C", errReply},
		{"A", ""},
		{"A", accepted},
		{"B", ""},
		{logBroadcastTopic, accepted},
	}
	pubs := make([]*command, 0, len(want))
	for _, cmd := range p.commands {
		if len(cmd.args) > 0 && strings.EqualFold(cmd.args[0], "publish") {
			pubs = append(pubs, cmd)
		}
	}
	if len(pubs) != len(want) {
		return fmt.Errorf("日志检查观测到 PUBLISH 次数 %d，预期 %d", len(pubs), len(want))
	}
	for i, exp := range want {
		cmd := pubs[i]
		if len(cmd.args) != 3 || cmd.args[1] != exp.topic || cmd.reply != exp.reply {
			return fmt.Errorf("第 %d 条 PUBLISH 记录不符：topic=%q reply=%q，预期 topic=%q reply=%q",
				i+1, cmd.args[1], cmd.reply, exp.topic, exp.reply)
		}
	}
	return nil
}
