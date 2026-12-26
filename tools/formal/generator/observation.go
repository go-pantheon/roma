package generator

import (
	"cmp"
	"context"
	"slices"

	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

// Binding is private to the controller exchange after successful logins.
type Binding struct {
	Slot       int64  `json:"slot"`
	UID        int64  `json:"uid"`
	Connection string `json:"connection"`
	Protocol   string `json:"protocol"`
	Peer       string `json:"peer"`
}

func (h Hooks) valid(parts int) bool {
	if h.Ready == nil && h.Observed == nil {
		return h.Publish != nil
	}
	return parts == 1 && h.Ready != nil && h.Observed != nil && h.Publish == nil
}

func (w *worker) binding() (Binding, bool) {
	s, ok := w.s.(interface {
		Endpoint() (string, string, string)
	})
	if !ok || !w.loginOK || w.s.UID() != w.uid {
		return Binding{}, false
	}
	protocol, peer, connection := s.Endpoint()
	if protocol != string(w.reader.Protocol) || peer == "" || connection == "" {
		return Binding{}, false
	}
	return Binding{w.reader.Slot, w.uid, connection, protocol, peer}, true
}

func (b *batch) observeReady(ctx context.Context) error {
	rows := make([]Binding, 0, len(b.workers))
	for _, w := range b.workers {
		row, ok := w.binding()
		if !ok {
			return ErrIdentity
		}
		w.boundSession = row
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b Binding) int { return cmp.Compare(a.Slot, b.Slot) })
	return b.hooks.Ready(ctx, b.report.Meter.Identity, rows)
}

func (b *batch) deliver(ctx context.Context, w windows.Window, parts [][]workload.Coverage) (*windows.Window, error) {
	if b.hooks.Observed == nil {
		return b.hooks.Publish(ctx, w)
	}
	if b.roster.CheckWindow(w.Start, parts...) != nil {
		return nil, windows.ErrEvidence
	}
	targets := make(map[int64]int64, len(b.workers))
	for _, worker := range b.workers {
		room := worker.targets[w.Index+1]
		if room == 0 || room != worker.targets[0] {
			return nil, ErrIdentity
		}
		targets[worker.reader.Slot] = room
	}
	return nil, b.hooks.Observed(ctx, w, targets)
}
