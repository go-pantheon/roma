package actor

import (
	"errors"
	"testing"
)

func TestAddressIsolation(t *testing.T) {
	t.Parallel()
	type scope struct {
		kind string
		id   int64
	}
	type point struct{ x, y int }
	type address = Address[scope, point]
	g := New[address](2, 1)
	ctx := t.Context()
	base := address{Scope: scope{"world", 1}, Kind: "tile", Key: point{2, 3}}
	noop := func() error { return nil }
	err := g.Do(ctx, base, func() error {
		if err := g.Do(ctx, base, noop); !errors.Is(err, ErrBusy) {
			t.Fatalf("same address: %v", err)
		}
		for _, other := range []address{
			{Scope: scope{"zone", 1}, Kind: base.Kind, Key: base.Key},
			{Scope: scope{"world", 2}, Kind: base.Kind, Key: base.Key},
			{Scope: base.Scope, Kind: "unit", Key: base.Key},
			{Scope: base.Scope, Kind: base.Kind, Key: point{3, 2}},
		} {
			if err := g.Do(ctx, other, noop); err != nil {
				t.Fatalf("distinct address %+v: %v", other, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
