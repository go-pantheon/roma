package generator

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/tools/formal/windows"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

func exchange[T any](ctx context.Context, link [2]chan T, index int, v T) (T, error) {
	var empty T
	select {
	case link[index] <- v:
	case <-ctx.Done():
		return empty, ctx.Err()
	}
	select {
	case peer := <-link[1-index]:
		return peer, nil
	case <-ctx.Done():
		return empty, ctx.Err()
	}
}

func TestTwoIndependentDrivers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ready := [2]chan Ready{make(chan Ready, 1), make(chan Ready, 1)}
		next := [2]chan windows.Window{make(chan windows.Window, 1), make(chan windows.Window, 1)}
		loads := [2]*rig{setup(t, workload.SSkew), setup(t, workload.SSkew)}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		results := make(chan Report, 2)
		for i, f := range loads {
			f.config.Index = i
			f.config.Parts = 2
			f.hooks.Join = func(ctx context.Context, local Ready) (Ready, error) {
				return exchange(ctx, ready, i, local)
			}
			f.hooks.Publish = func(ctx context.Context, local windows.Window) (*windows.Window, error) {
				f.output = append(f.output, local)
				peer, err := exchange(ctx, next, i, local)
				return &peer, err
			}
			go func() {
				r, err := run(ctx, f.config, f.hooks, f.deps)
				if err != nil {
					t.Errorf("partition: %v", err)
					cancel()
				}
				results <- r
			}()
		}
		for range 2 {
			r := <-results
			if r.Sealed != 10 || r.LoggedIn != 2 || r.Closed != 2 || r.Measured.OK != 720 {
				t.Error("partition counted twice or lost")
			}
		}
		for i, s := range loads[0].sessions {
			if s.login == loads[1].sessions[i].login {
				t.Fatal("session overlap or omission")
			}
		}
		if len(loads[0].output) != 10 || len(loads[1].output) != 10 {
			t.Fatal("missing raw windows")
		}
	})
}

func TestPeerDriftOrMissingWindow(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"clock", "subset", "fixture", "duplicate", "missing", "wrong-window", "wrong-digest"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				checkPeerFailure(t, mode)
			})
		})
	}
}

func checkPeerFailure(t *testing.T, mode string) {
	t.Helper()
	f := setup(t, workload.G1)
	f.config.Parts = 2
	p, err := workload.New(f.config.Plan)
	if err != nil {
		t.Fatal(err)
	}
	readers, err := p.Part(1, 2)
	if err != nil {
		t.Fatal(err)
	}
	f.hooks.Join = func(_ context.Context, local Ready) (Ready, error) {
		peer := local
		peer.Identity.Driver = "load-1"
		peer.Logins = nil
		for _, r := range readers {
			peer.Logins = append(peer.Logins, workload.Login{Slot: r.Slot, UID: r.Slot + 100})
		}
		switch mode {
		case "clock":
			peer.LoginOrigin++
		case "subset":
			peer.Logins = peer.Logins[:1]
		case "fixture":
			peer.Fixtures[0]++
		case "duplicate":
			peer.Logins[0].UID = local.Logins[0].UID
		}
		return peer, nil
	}
	f.hooks.Publish = func(_ context.Context, w windows.Window) (*windows.Window, error) {
		if mode == "missing" {
			return nil, nil
		}
		w.Driver = "load-1"
		if mode == "wrong-window" {
			w.Index++
		}
		if mode == "wrong-digest" {
			w.Users = []windows.Coverage{w.Users[0], w.Users[1]}
			for i, r := range readers {
				w.Users[i].UID = r.Slot
				w.Users[i].Digest = "wrong"
			}
		}
		return &w, nil
	}
	got, err := run(t.Context(), f.config, f.hooks, f.deps)
	if err == nil || got.Closed != 2 {
		t.Fatal("invalid peer evidence accepted")
	}
	if mode == "missing" || mode == "wrong-window" || mode == "wrong-digest" {
		if got.Sealed != 1 || !errors.Is(err, windows.ErrEvidence) {
			t.Fatal("wrong first-window failure")
		}
	} else if got.Warm.OK != 0 || got.Sealed != 0 {
		t.Fatal("invalid peer entered measurement")
	}
}
