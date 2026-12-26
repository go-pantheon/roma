package loadcmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/windows"
)

type publication struct {
	Sum    string         `json:"sum"`
	Window windows.Window `json:"window"`
}

type stored struct {
	Saved bool   `json:"saved"`
	Index int    `json:"index"`
	Sum   string `json:"sum"`
}

type paired struct {
	stored
	Peer publication `json:"peer"`
}

func windowSum(w windows.Window) string { return digest(w) }
func digest(w any) string {
	raw, err := json.Marshal(w)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func (d *driver) publish(ctx context.Context, w windows.Window) (*windows.Window, error) {
	return d.sendWindow(ctx, w, nil)
}

func (d *driver) publishObserved(ctx context.Context, w windows.Window, rooms map[int64]int64) error {
	_, err := d.sendWindow(ctx, w, rooms)
	return err
}

func (d *driver) sendWindow(ctx context.Context, w windows.Window, rooms map[int64]int64) (*windows.Window, error) {
	d.Stage = "publish"
	dual := d.cfg.Parts == 2
	if dual != d.joined || d.next >= d.cfg.Windows || !d.local(w.Identity) || !d.aligned(w, d.Driver) {
		return nil, d.invalid()
	}
	data := publication{Sum: windowSum(w), Window: w}
	if data.Sum == "" {
		return nil, d.invalid()
	}
	want := stored{Saved: true, Index: w.Index, Sum: data.Sum}
	var peer *windows.Window
	if dual {
		ack, err := exchange[paired](ctx, d.pipe, "publish", data)
		if err != nil {
			return nil, err
		}
		peer = &ack.Peer.Window
		if ack.stored != want || peer.Identity != d.peer() || !d.aligned(*peer, 1-d.Driver) ||
			ack.Peer.Sum == "" || windowSum(*peer) != ack.Peer.Sum {
			return nil, d.invalid()
		}
	} else {
		var payload any = data
		if d.V == 3 {
			obs, ok := d.observation(data, rooms)
			if !ok {
				return nil, d.invalid()
			}
			payload = obs
		}
		ack, err := exchange[stored](ctx, d.pipe, "publish", payload)
		if err != nil {
			return nil, err
		}
		if ack != want {
			return nil, d.invalid()
		}
	}
	combined := windows.Combined(w, peer)
	if !combined.WarmPassed() {
		return nil, d.invalid()
	}
	if w.Index == 0 {
		for _, u := range w.Users {
			d.warm.Planned += int64(4 * u.Planned)
			d.warm.OK += int64(u.WarmBeat + u.WarmOK)
			d.warm.MissedBusy += int64(u.WarmMissedBusy)
			d.warm.MissedLate += int64(u.WarmMissedLate)
		}
	}
	if !combined.Passed() {
		d.failed++
	}
	for _, g := range w.Groups {
		add(&d.measured, g)
	}
	d.next++
	d.Stage = "run"
	return peer, nil
}

// Generator checks each schedule digest with Roster.CheckWindow. Cross-check
// the raw partition and group counts here before trusting a persisted frame.
func (d *driver) aligned(w windows.Window, index int) bool {
	slots := d.slots[index]
	if w.Index != d.next || w.Start != generator.Warmup+time.Duration(d.next)*windows.Width || w.Resolution != windows.Bucket ||
		len(w.Users) != len(slots) || len(w.Groups) != len(d.groups[index]) || w.Drops < 0 || w.Drops > len(slots) ||
		!w.Burst && (len(w.Bursts) != 0 || w.BurstReaders != 0) {
		return false
	}
	var planned, ok int
	for i, u := range w.Users {
		if u.UID != slots[i] || u.Planned != d.perSlot[u.UID] || u.OK < 0 || u.OK > u.Planned || len(u.Digest) != 64 {
			return false
		}
		planned += u.Planned
		ok += u.OK
	}
	prev := ""
	for _, g := range w.Groups {
		if g.Group <= prev || g.Start != w.Start || g.Planned <= 0 || g.Planned != d.groups[index][g.Group] {
			return false
		}
		prev = g.Group
		planned -= g.Planned
		ok -= g.OK
	}
	return planned == 0 && ok == 0 && w.ValidVisitors()
}

func add(c *generator.Counts, g windows.Group) {
	c.Planned += int64(g.Planned)
	c.OK += int64(g.OK)
	c.Busy += int64(g.Busy)
	c.Full += int64(g.Full)
	c.Errors += int64(g.Errors)
	c.Timeout += int64(g.Timeout)
	c.MissedBusy += int64(g.MissedBusy)
	c.MissedLate += int64(g.MissedLate)
	c.Late += int64(g.Late)
}
