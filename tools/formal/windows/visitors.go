package windows

import "strings"

// ValidVisitors reconciles individual coverage with the local protocol/key
// groups. It is distinct from the performance gate on the combined sample.
func (w Window) ValidVisitors() bool {
	type totals struct{ planned, ok, refused int }
	sums := map[string]totals{}
	add := func(key string, n, ok, rejected int) {
		t := sums[key]
		sums[key] = totals{t.planned + n, t.ok + ok, t.refused + rejected}
	}
	if w.Drops != 0 || len(w.Users) == 0 {
		return false
	}
	var last int64
	for _, u := range w.Users {
		if !u.consistent() || u.UID <= last || u.Business > 750 || u.Planned-u.Business != 6 || u.OK <= u.BusinessOK ||
			!validGroup(u.Path) || u.Refused < 0 || u.Refused > u.Business-u.BusinessOK {
			return false
		}
		last = u.UID
		protocol, _, _ := strings.Cut(u.Path, "/")
		add(protocol+"/heartbeat", 6, u.OK-u.BusinessOK, 0)
		if u.Business > 0 {
			if operation(u.Path) != "detail" || u.BusinessOK == 0 && u.Refused != u.Business {
				return false
			}
			add(u.Path, u.Business, u.BusinessOK, u.Refused)
		} else if operation(u.Path) != "heartbeat" {
			return false
		}
		if !u.validWarm(w.Index) {
			return false
		}
	}
	for _, g := range w.Groups {
		if g.Start != w.Start || !g.consistent() || g.Errors != 0 || g.Timeout != 0 || g.Rejected != g.Busy+g.Full || sums[g.Group] != (totals{g.Planned, g.OK, g.Rejected}) {
			return false
		}
		delete(sums, g.Group)
	}
	return len(sums) == 0
}

// WarmPassed applies the separate warmup budget only after partition union.
func (w Window) WarmPassed() bool {
	if w.Index != 0 {
		return true
	}
	type total struct{ planned, ok int }
	groups := map[string]total{}
	for _, u := range w.Users {
		if u.WarmBeat != 24 {
			return false
		}
		g := groups[u.Path]
		g.planned += 4 * u.Business
		g.ok += u.WarmOK
		groups[u.Path] = g
	}
	for _, g := range groups {
		if g.ok < g.planned-g.planned/20 {
			return false
		}
	}
	return true
}

func (u Coverage) validWarm(index int) bool {
	if index != 0 {
		return u.WarmBeat == 0 && u.WarmOK == 0 && u.WarmMissedBusy == 0 && u.WarmMissedLate == 0
	}
	return u.WarmBeat == 24 && u.WarmOK >= 0 && u.WarmOK <= 4*u.Business && (u.Business == 0 || u.WarmOK > 0) &&
		u.WarmMissedBusy >= 0 && u.WarmMissedBusy <= 4*u.Business-u.WarmOK && u.WarmMissedLate == 4*u.Business-u.WarmOK-u.WarmMissedBusy
}
