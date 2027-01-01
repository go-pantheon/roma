package biz

import (
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/roma/app/player/internal/app/basic/gate/domain/object"
	statusobj "github.com/go-pantheon/roma/app/player/internal/app/status/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	minOfflineDuration = time.Minute * 5
	nameMinLength      = 1
	nameMaxLength      = 12
)

type UserUseCase struct {
	log             *slog.Logger
	mgr             *core.Manager
	do              *domain.UserDomain
	storageDo       *storagedo.StorageDomain
	delivery        settlement.DeliveryStore
	deliveryMetrics *deliveryBlockMetrics
	timerStore      timers.Store
	timerRegistry   *timers.Registry
	timerDriver     *timers.PlayerDriver
}

func NewUserUseCase(mgr *core.Manager, do *domain.UserDomain, storageDo *storagedo.StorageDomain, logger *slog.Logger) *UserUseCase {
	if storageDo == nil {
		panic("user: storageDo is required")
	}

	uc := &UserUseCase{
		log:       logger.With("module", "player/user/gate/biz"),
		mgr:       mgr,
		do:        do,
		storageDo: storageDo,
	}

	mgr.RegisterOnCreatedEvent(uc.onCreated)
	mgr.RegisterSecondTick(uc.SecondTick)
	mgr.RegisterSecondTickTail(func(ctx life.Context) error {
		return uc.deliverTick(ctx.(core.Context))
	})

	return uc
}

func (uc *UserUseCase) onCreated(ctx core.Context) error {
	ctime := ctx.Now()

	user := ctx.User()

	user.SID = ctx.SID()

	user.Basic().CreatedAt = ctime
	user.Status().ClientIP = ctx.ClientIP()
	user.Status().LoginAt = ctime
	user.Status().LatestOnlineAt = ctime

	ctx.Changed(object.ModuleKey, statusobj.ModuleKey)

	return nil
}

func advanceOnline(ctx core.Context, at time.Time, login bool) bool {
	s := ctx.User().Status()
	// Match the whole seconds stored in the player snapshot.
	now := at.Truncate(time.Second)
	latest := s.LatestOnlineAt.Truncate(time.Second)
	if now.Before(latest) {
		return false
	}

	midnight := xtime.StartOfDay(now)
	missingReset := s.NextDailyResetAt.IsZero() || s.NextDailyResetAt.Unix() == 0
	reset := !now.Before(s.NextDailyResetAt)
	if missingReset {
		reset = !latest.IsZero() && latest.Before(midnight)
	}
	if reset {
		s.DailyOnlineDuration = 0
		s.NextDailyResetAt = xtime.NextDailyTime(now, 0)
	}

	start := latest
	if since := life.OnlineSince(ctx).Truncate(time.Second); since.After(start) {
		start = since
	}
	reconnected := !latest.IsZero() && !start.After(now) && start.Sub(latest) >= minOfflineDuration
	if reconnected {
		s.LoginAt, s.LogoutAt, s.LatestOnlineAt = start, latest, start
	}
	if !now.After(start) || (login && start.IsZero()) {
		return reset || reconnected
	}
	if missingReset && !reset {
		s.NextDailyResetAt = xtime.NextDailyTime(now, 0)
	}
	if elapsed := now.Sub(start); elapsed >= minOfflineDuration {
		s.LoginAt = now
		s.LogoutAt = latest
	} else {
		s.TotalOnlineDuration += elapsed
		if start.Before(midnight) {
			start = midnight
		}
		s.DailyOnlineDuration += now.Sub(start)
	}
	s.LatestOnlineAt = now
	return true
}

func (uc *UserUseCase) SecondTick(ctx core.Context) error {
	if advanceOnline(ctx, ctx.Now(), false) {
		ctx.Changed(statusobj.ModuleKey)
	}
	return nil
}

func (uc *UserUseCase) Login(ctx core.Context, cs *climsg.CSLogin) (*climsg.SCLogin, error) {
	user := ctx.User()
	basic, err := user.EncodeClientBasic()
	if err != nil {
		return nil, err
	}
	if err := uc.storageDo.Recover(ctx); err != nil {
		return nil, err
	}

	ip := ctx.ClientIP()
	now := ctx.Now()
	if advanceOnline(ctx, now, true) || user.Status().ClientIP != ip {
		user.Status().ClientIP = ip
		ctx.Changed(statusobj.ModuleKey)
	}

	sc := &climsg.SCLogin{
		Code:       climsg.SCLogin_Succeeded,
		User:       user.EncodeClientWithBasic(basic),
		ServerTime: now.Unix(),
		Newborn:    user.GetAndResetNewborn(),
	}
	if err := uc.deliverPayment(ctx, false); err != nil {
		return nil, err
	}
	if uc.timerDriver != nil {
		uc.timerDriver.Attach(ctx)
	}
	return sc, nil
}

func (uc *UserUseCase) UpdateName(ctx core.Context, cs *climsg.CSUpdateName) (*climsg.SCUpdateName, error) {
	sc := &climsg.SCUpdateName{}

	name := strings.TrimSpace(cs.Name)

	if size := utf8.RuneCountInString(name); size < nameMinLength || size > nameMaxLength {
		sc.Code = climsg.SCUpdateName_ErrNameIllegal
		return sc, nil
	}

	basic := ctx.User().Basic()

	if name == basic.Name {
		sc.Code = climsg.SCUpdateName_ErrNameNotChanged
		return sc, nil
	}

	basic.Name = name

	ctx.Changed(object.ModuleKey)

	sc.Code = climsg.SCUpdateName_Succeeded

	return sc, nil
}

func (uc *UserUseCase) SetGender(ctx core.Context, cs *climsg.CSSetGender) (*climsg.SCSetGender, error) {
	sc := &climsg.SCSetGender{}

	if cs.Gender != object.GenderMale && cs.Gender != object.GenderFemale {
		sc.Code = climsg.SCSetGender_ErrGenderIllegal
		return sc, nil
	}

	basic := ctx.User().Basic()
	if basic.Gender != object.GenderUnset {
		sc.Code = climsg.SCSetGender_ErrGenderSet
		return sc, nil
	}

	basic.Gender = cs.Gender

	ctx.Changed(object.ModuleKey)

	sc.Code = climsg.SCSetGender_Succeeded

	return sc, nil
}
