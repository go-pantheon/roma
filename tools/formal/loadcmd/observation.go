package loadcmd

import (
	"context"
	"encoding/hex"
	"net/netip"
	"slices"

	"github.com/go-pantheon/roma/tools/formal/generator"
	"github.com/go-pantheon/roma/tools/formal/windows"
)

type clockRequest struct {
	Sample int   `json:"sample"`
	Unix   int64 `json:"unix_ns"`
}
type clockReply struct {
	Sample int `json:"sample"`
}

func initial[T any](ctx context.Context, j *job, op string) (T, error) {
	if j.V == 3 {
		var zero T
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, exchangeLimit)
		defer cancel()
		j.Stage = "clock"
		var ns int64
		for i := range 4 {
			ack, err := exchange[clockReply](ctx, j.pipe, "clock", clockRequest{i, ns})
			now := j.receivedNS
			if err != nil {
				return zero, err
			}
			if ack.Sample != i || i < 3 && now <= ns {
				return zero, j.invalid()
			}
			ns = now
		}
		j.Stage = op
	}
	return exchange[T](ctx, j.pipe, op, struct{}{})
}

type readyData struct {
	Plan   string              `json:"plan"`
	Origin int64               `json:"origin"`
	Rows   []generator.Binding `json:"rows"`
}
type readyAck struct {
	Saved bool   `json:"saved"`
	Ready string `json:"ready"`
}

func (d *driver) validBindings(rows []generator.Binding) bool {
	readers, err := d.plan.Part(0, 1)
	if err != nil || len(rows) != 256 || len(rows) != len(readers) {
		return false
	}
	seen := make(map[string]bool)
	users := make(map[int64]bool)
	var host netip.Addr
	for _, r := range readers {
		row := rows[r.Slot-1]
		if row.Slot != r.Slot || row.UID <= 0 || d.owners[row.UID] || users[row.UID] || row.Protocol != string(r.Protocol) {
			return false
		}
		users[row.UID] = true
		token, err := hex.DecodeString(row.Connection)
		if err != nil || len(token) != 16 || [16]byte(token) == [16]byte{} || hex.EncodeToString(token) != row.Connection || seen[row.Connection] {
			return false
		}
		seen[row.Connection] = true
		addr, err := netip.ParseAddrPort(row.Peer)
		port := uint16(7001)
		if row.Protocol == "ws" {
			port = 7002
		}
		if err != nil || !addr.Addr().Is4() || !addr.Addr().IsPrivate() || addr.Port() != port || addr.String() != row.Peer || host.IsValid() && host != addr.Addr() {
			return false
		}
		host = addr.Addr()
	}
	return true
}

func (d *driver) ready(ctx context.Context, id windows.Identity, rows []generator.Binding) error {
	d.Stage = "ready"
	if d.readySum != "" || d.next != 0 || !d.local(id) || !d.validBindings(rows) {
		return d.invalid()
	}
	q := readyData{id.Plan, id.Origin, slices.Clone(rows)}
	sum := digest(q)
	ack, err := exchange[readyAck](ctx, d.pipe, "ready", q)
	if err != nil {
		return err
	}
	if sum == "" || !ack.Saved || ack.Ready != sum {
		return d.invalid()
	}
	d.bindings, d.readySum = q.Rows, sum
	d.Stage = "run"
	return nil
}

type observedRow struct {
	Slot       int64  `json:"slot"`
	Connection string `json:"connection"`
	Room       int64  `json:"room"`
	Detail     int    `json:"detail_ok"`
	Beat       int    `json:"beat_ok"`
	WarmDetail int    `json:"warm_detail_ok"`
	WarmBeat   int    `json:"warm_beat_ok"`
}
type observation struct {
	Run    string        `json:"run"`
	Plan   string        `json:"plan"`
	Origin int64         `json:"origin"`
	Index  int           `json:"index"`
	Sum    string        `json:"sum"`
	Ready  string        `json:"ready"`
	Rows   []observedRow `json:"rows"`
}
type observedPublication struct {
	Window   windows.Window `json:"window"`
	Sum      string         `json:"sum"`
	Observed observation    `json:"observed"`
	Digest   string         `json:"observed_sha256"`
}

func (d *driver) observation(p publication, rooms map[int64]int64) (observedPublication, bool) {
	w := p.Window
	var empty observedPublication
	if d.readySum == "" || len(rooms) != len(d.bindings) || len(w.Users) != len(rooms) {
		return empty, false
	}
	readers, err := d.plan.Part(0, 1)
	if err != nil {
		return empty, false
	}
	for _, r := range readers {
		if rooms[r.Slot] != r.RoomID {
			return empty, false
		}
	}
	o := observation{w.Run, w.Plan, w.Origin, w.Index, p.Sum, d.readySum, make([]observedRow, len(w.Users))}
	for i, u := range w.Users {
		b := d.bindings[i]
		if b.Slot != u.UID {
			return empty, false
		}
		o.Rows[i] = observedRow{u.UID, b.Connection, rooms[u.UID], u.BusinessOK, u.OK - u.BusinessOK, u.WarmOK, u.WarmBeat}
	}
	sum := digest(o)
	return observedPublication{w, p.Sum, o, sum}, sum != ""
}
