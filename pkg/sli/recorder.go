// Package sli provides bounded, zero-allocation Prometheus SLI recorders
// for Roma services exposed via the existing :8000/metrics endpoint.
package sli

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ServiceRoom   = "room"
	ServicePlayer = "player"

	OutcomeOK       = "ok"
	OutcomeRejected = "rejected"
	OutcomeError    = "error"

	ErrorInternal     = "internal"
	ErrorTimeout      = "timeout"
	ErrorUnavailable  = "unavailable"
	ErrorInvalid      = "invalid"
	ErrorUnauthorized = "unauthorized"
	ErrorOther        = "other"

	OpBind  = "bind"
	OpOther = "other"

	ReasonAdmissionClosed   = "admission_closed"
	ReasonFencedOrRedirect  = "fenced_or_redirect"
	ReasonRoomBusy          = "room_busy"
	ReasonReadBusy          = "read_busy"
	ReasonReadWindowFull    = "read_window_full"
	ReasonCommandWindowFull = "command_window_full"
	ReasonWindowFull        = "window_full"
	ReasonReplyQueueFull    = "reply_queue_full"
	ReasonDuplicate         = "duplicate"
	ReasonRequestTooLarge   = "request_too_large"
	ReasonInvalidArgument   = "invalid_argument"
	ReasonOther             = "other"

	StageFirstFrame  = "first_frame"
	StageMidFragment = "mid_fragment"

	CloseEOF        = "eof"
	CloseCanceled   = "canceled"
	CloseOtherError = "other_error"
)

var (
	durationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0}

	allOutcomes = []string{OutcomeOK, OutcomeRejected, OutcomeError}
	allErrors   = []string{ErrorInternal, ErrorTimeout, ErrorUnavailable, ErrorInvalid, ErrorUnauthorized, ErrorOther}

	roomOps = []string{
		OpBind, "room_list", "room_detail", "create_room", "invite_room", "agree_invite",
		"request_join", "approve_join", "kick_user", "close_room", "leave_room", OpOther,
	}
	roomReasons = []string{
		ReasonAdmissionClosed, ReasonFencedOrRedirect, ReasonRoomBusy, ReasonReadBusy,
		ReasonReadWindowFull, ReasonCommandWindowFull, ReasonDuplicate, ReasonRequestTooLarge,
		ReasonInvalidArgument, ReasonOther,
	}

	playerOps     = []string{OpBind, "system", "player", "room", OpOther}
	playerReasons = []string{
		ReasonAdmissionClosed, ReasonFencedOrRedirect, ReasonReplyQueueFull, ReasonWindowFull,
		ReasonDuplicate, ReasonInvalidArgument, ReasonOther,
	}
)

// Family holds one shared set of the five pantheon_service_* Prometheus collectors
// (the four base service collectors plus the Room-only stream-close collector)
// registered once on a Registerer so multiple service Recorders never collide.
type Family struct {
	requests         *prometheus.CounterVec
	errors           *prometheus.CounterVec
	duration         *prometheus.HistogramVec
	rejections       *prometheus.CounterVec
	roomStreamCloses *prometheus.CounterVec
}

// NewFamily creates and registers the bounded SLI collectors on reg.
func NewFamily(reg prometheus.Registerer) *Family {
	f := &Family{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pantheon_service_requests_total",
			Help: "Total bounded logical service requests by service, op, and outcome.",
		}, []string{"service", "op", "outcome"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pantheon_service_errors_total",
			Help: "Total bounded service errors by service, op, and error_class.",
		}, []string{"service", "op", "error_class"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "pantheon_service_request_duration_seconds",
			Help:    "In-process service request handling duration in seconds.",
			Buckets: durationBuckets,
		}, []string{"service", "op"}),
		rejections: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pantheon_service_rejections_total",
			Help: "Total bounded service rejections by service and reason.",
		}, []string{"service", "reason"}),
		roomStreamCloses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pantheon_service_room_stream_closes_total",
			Help: "Total bounded Room receive-stage stream close events by service, stage, and cause.",
		}, []string{"service", "stage", "cause"}),
	}
	if reg != nil {
		reg.MustRegister(f.requests, f.errors, f.duration, f.rejections, f.roomStreamCloses)
	}
	return f
}

type roomCloseCounters struct {
	firstFrameEOF        prometheus.Counter
	firstFrameCanceled   prometheus.Counter
	firstFrameOtherError prometheus.Counter
	midFragEOF           prometheus.Counter
	midFragCanceled      prometheus.Counter
	midFragOtherError    prometheus.Counter
}

type opCounters struct {
	ok       prometheus.Counter
	rejected prometheus.Counter
	err      prometheus.Counter
	duration prometheus.Observer
	errClass map[string]prometheus.Counter
	errOther prometheus.Counter
}

// Recorder pre-binds all allowed label combinations for zero-allocation hot paths.
// Note: CounterVec and HistogramVec updates are not atomic across scrape boundaries;
// conservation equations hold in quiescent / unit-test states.
type Recorder struct {
	ops        map[string]*opCounters
	otherOp    *opCounters
	reasons    map[string]prometheus.Counter
	otherRej   prometheus.Counter
	roomCloses *roomCloseCounters
}

// Recorder builds a pre-bound Recorder for service ("room" or "player") on this Family.
func (f *Family) Recorder(service string) *Recorder {
	opsList, reasonsList := roomOps, roomReasons
	if service == ServicePlayer {
		opsList, reasonsList = playerOps, playerReasons
	}
	r := &Recorder{
		ops:     make(map[string]*opCounters, len(opsList)),
		reasons: make(map[string]prometheus.Counter, len(reasonsList)),
	}
	for _, op := range opsList {
		oc := &opCounters{
			ok:       f.requests.WithLabelValues(service, op, OutcomeOK),
			rejected: f.requests.WithLabelValues(service, op, OutcomeRejected),
			err:      f.requests.WithLabelValues(service, op, OutcomeError),
			duration: f.duration.WithLabelValues(service, op),
			errClass: make(map[string]prometheus.Counter, len(allErrors)),
		}
		for _, ec := range allErrors {
			oc.errClass[ec] = f.errors.WithLabelValues(service, op, ec)
		}
		oc.errOther = oc.errClass[ErrorOther]
		r.ops[op] = oc
	}
	r.otherOp = r.ops[OpOther]
	for _, reason := range reasonsList {
		r.reasons[reason] = f.rejections.WithLabelValues(service, reason)
	}
	r.otherRej = r.reasons[ReasonOther]
	if service == ServiceRoom {
		r.roomCloses = &roomCloseCounters{
			firstFrameEOF:        f.roomStreamCloses.WithLabelValues(ServiceRoom, StageFirstFrame, CloseEOF),
			firstFrameCanceled:   f.roomStreamCloses.WithLabelValues(ServiceRoom, StageFirstFrame, CloseCanceled),
			firstFrameOtherError: f.roomStreamCloses.WithLabelValues(ServiceRoom, StageFirstFrame, CloseOtherError),
			midFragEOF:           f.roomStreamCloses.WithLabelValues(ServiceRoom, StageMidFragment, CloseEOF),
			midFragCanceled:      f.roomStreamCloses.WithLabelValues(ServiceRoom, StageMidFragment, CloseCanceled),
			midFragOtherError:    f.roomStreamCloses.WithLabelValues(ServiceRoom, StageMidFragment, CloseOtherError),
		}
	}
	_ = allOutcomes
	return r
}

// NewRecorder creates a standalone Family on reg and returns the bound Recorder.
// Intended for isolated unit tests with prometheus.NewRegistry().
func NewRecorder(service string, reg prometheus.Registerer) *Recorder {
	return NewFamily(reg).Recorder(service)
}

type defaultSet struct {
	reg        prometheus.Registerer
	familyOnce sync.Once
	family     *Family
	roomOnce   sync.Once
	room       *Recorder
	playerOnce sync.Once
	player     *Recorder
}

func newDefaultSet(reg prometheus.Registerer) *defaultSet {
	return &defaultSet{reg: reg}
}

func (d *defaultSet) sharedFamily() *Family {
	d.familyOnce.Do(func() {
		d.family = NewFamily(d.reg)
	})
	return d.family
}

func (d *defaultSet) Room() *Recorder {
	d.roomOnce.Do(func() {
		d.room = d.sharedFamily().Recorder(ServiceRoom)
	})
	return d.room
}

func (d *defaultSet) Player() *Recorder {
	d.playerOnce.Do(func() {
		d.player = d.sharedFamily().Recorder(ServicePlayer)
	})
	return d.player
}

var defaults = newDefaultSet(prometheus.DefaultRegisterer)

// DefaultRoom returns the process-wide singleton Room SLI Recorder.
func DefaultRoom() *Recorder {
	return defaults.Room()
}

// DefaultPlayer returns the process-wide singleton Player SLI Recorder.
func DefaultPlayer() *Recorder {
	return defaults.Player()
}

func (r *Recorder) op(name string) *opCounters {
	if oc, ok := r.ops[name]; ok {
		return oc
	}
	return r.otherOp
}

// RecordOK records one successful logical request and its in-process duration.
func (r *Recorder) RecordOK(op string, d time.Duration) {
	if r == nil {
		return
	}
	oc := r.op(op)
	oc.ok.Inc()
	oc.duration.Observe(d.Seconds())
}

// RecordRejected records one explicitly rejected request with a bounded reason.
func (r *Recorder) RecordRejected(op, reason string, d time.Duration) {
	if r == nil {
		return
	}
	oc := r.op(op)
	oc.rejected.Inc()
	oc.duration.Observe(d.Seconds())
	if c, ok := r.reasons[reason]; ok {
		c.Inc()
	} else {
		r.otherRej.Inc()
	}
}

// RecordError records one failed request with a bounded error_class.
func (r *Recorder) RecordError(op, errClass string, d time.Duration) {
	if r == nil {
		return
	}
	oc := r.op(op)
	oc.err.Inc()
	oc.duration.Observe(d.Seconds())
	if c, ok := oc.errClass[errClass]; ok {
		c.Inc()
	} else {
		oc.errOther.Inc()
	}
}

// RecordRoomStreamClose records one bounded Room receive-stage stream close event.
// Non-Room recorders, nil recorders, and unknown stage/cause values are ignored
// so no dynamic series can ever be created.
func (r *Recorder) RecordRoomStreamClose(stage, cause string) {
	if r == nil || r.roomCloses == nil {
		return
	}
	switch stage {
	case StageFirstFrame:
		switch cause {
		case CloseEOF:
			r.roomCloses.firstFrameEOF.Inc()
		case CloseCanceled:
			r.roomCloses.firstFrameCanceled.Inc()
		case CloseOtherError:
			r.roomCloses.firstFrameOtherError.Inc()
		}
	case StageMidFragment:
		switch cause {
		case CloseEOF:
			r.roomCloses.midFragEOF.Inc()
		case CloseCanceled:
			r.roomCloses.midFragCanceled.Inc()
		case CloseOtherError:
			r.roomCloses.midFragOtherError.Inc()
		}
	}
}

// ClassifyStreamClose maps a Room receive-stage stream close error to the bounded cause enum.
func ClassifyStreamClose(err error) string {
	if errors.Is(err, io.EOF) {
		return CloseEOF
	}
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return CloseCanceled
	}
	return CloseOtherError
}

// ClassifyError maps an error to the bounded error_class label enum.
func ClassifyError(err error) string {
	if err == nil {
		return ErrorOther
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTimeout
	}
	if errors.Is(err, ownership.ErrFenced) {
		return ErrorUnavailable
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded:
		return ErrorTimeout
	case codes.Unavailable:
		return ErrorUnavailable
	case codes.InvalidArgument:
		return ErrorInvalid
	case codes.PermissionDenied, codes.Unauthenticated:
		return ErrorUnauthorized
	case codes.Internal:
		return ErrorInternal
	default:
		return ErrorOther
	}
}

// RoomOp maps a Room client sequence number to the fixed low-cardinality op label.
func RoomOp(seq int32) string {
	switch cliseq.RoomSeq(seq) {
	case cliseq.RoomSeq_RoomList:
		return "room_list"
	case cliseq.RoomSeq_RoomDetail:
		return "room_detail"
	case cliseq.RoomSeq_CreateRoom:
		return "create_room"
	case cliseq.RoomSeq_InviteToJoinRoom:
		return "invite_room"
	case cliseq.RoomSeq_AgreeToInviteJoinRoom:
		return "agree_invite"
	case cliseq.RoomSeq_RequestToJoinRoom:
		return "request_join"
	case cliseq.RoomSeq_ApproveRequestToJoinRoom:
		return "approve_join"
	case cliseq.RoomSeq_KickUserFromRoom:
		return "kick_user"
	case cliseq.RoomSeq_CloseRoom:
		return "close_room"
	case cliseq.RoomSeq_LeaveRoom:
		return "leave_room"
	default:
		return OpOther
	}
}

// PlayerOp maps a Player client module ID to the fixed low-cardinality op label.
func PlayerOp(mod int32) string {
	switch climod.ModuleID(mod) {
	case climod.ModuleID_System:
		return "system"
	case climod.ModuleID_User:
		return "player"
	case climod.ModuleID_Room:
		return "room"
	default:
		return OpOther
	}
}
