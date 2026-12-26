package workload_test

import (
	"math"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/go-pantheon/roma/tools/formal/workload"
)

const base int64 = 1<<54 + 3

func config(profile workload.Profile, n, gates int) workload.Config {
	return workload.Config{Profile: profile, Readers: n, Gates: gates, Protocol: workload.Mixed, Seed: 37, FirstRoom: base}
}

func plan(t *testing.T, c workload.Config) *workload.Plan {
	t.Helper()
	p, err := workload.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func part(t *testing.T, p *workload.Plan, index, total int) []workload.Reader {
	t.Helper()
	rr, err := p.Part(index, total)
	if err != nil {
		t.Fatal(err)
	}
	return rr
}

func TestUnsupportedCombinations(t *testing.T) {
	t.Parallel()
	wrongH := config(workload.H, 4, 2)
	wrongH.Protocol = workload.TCP
	wrongS := config(workload.S, 32, 2)
	wrongS.Protocol = workload.WS
	badProtocol := config(workload.G1, 32, 1)
	badProtocol.Protocol = "kcp"
	for i, c := range []workload.Config{
		{}, config("write", 32, 2), config("member", 4, 2), config(workload.G0, 0, 1),
		config(workload.S, 2, 3), config(workload.SSkew, 3, 1), config(workload.G0, 3, 1),
		config(workload.G1, 2, 2), config(workload.H, 6, 2), config(workload.HBurst, 8, 1),
		config(workload.HSpread, 4, 4), wrongH, wrongS, badProtocol,
	} {
		if _, err := workload.New(c); err == nil {
			t.Fatalf("accepted invalid config %d", i)
		}
	}
	for _, room := range []int64{-1, 0, math.MaxInt64 - 256} {
		c := config(workload.S, 32, 4)
		c.FirstRoom = room
		if _, err := workload.New(c); err == nil {
			t.Fatal("accepted unsafe room range")
		}
	}
	p := plan(t, config(workload.HBurst, 4, 2))
	for _, pair := range [][2]int{{0, 2}, {0, 0}, {1, 1}, {-1, 1}, {0, 3}} {
		if _, err := p.Part(pair[0], pair[1]); err == nil {
			t.Fatal("invalid generator split")
		}
	}
}

func TestColdReplayAndLoginCadence(t *testing.T) {
	t.Parallel()
	pattern := regexp.MustCompile("^p[0-9a-f]{14}$")
	for _, c := range []workload.Config{config(workload.G0, 42, 1), config(workload.G1, 512, 1),
		config(workload.SSkew, 510, 4), config(workload.S, 258, 2), config(workload.H, 128, 2), config(workload.HSpread, 4, 2)} {
		p := plan(t, c)
		all := part(t, p, 0, 1)
		if !slices.Equal(all, part(t, plan(t, c), 0, 1)) {
			t.Fatal("unstable replay")
		}
		c.Seed++
		if slices.Equal(all, part(t, plan(t, c), 0, 1)) {
			t.Fatal("seed had no effect")
		}
		names := map[string]bool{}
		for i, room := range p.Rooms() {
			if room.LoginAt != time.Duration(i)*50*time.Millisecond || !pattern.MatchString(room.Owner) || names[room.Owner] {
				t.Fatal("bad setup account")
			}
			names[room.Owner] = true
		}
		bySlot := map[int64]workload.Reader{}
		for i, r := range all {
			if r.LoginAt != time.Duration(i)*50*time.Millisecond || !pattern.MatchString(r.Account) || names[r.Account] {
				t.Fatal("bad reader login")
			}
			names[r.Account] = true
			bySlot[r.Slot] = r
		}
		checkSplit(t, p, bySlot)
		all[0].Account = ""
		if part(t, p, 0, 1)[0].Account == "" {
			t.Fatal("mutable plan")
		}
	}
}

func checkSplit(t *testing.T, p *workload.Plan, bySlot map[int64]workload.Reader) {
	t.Helper()
	half := len(bySlot) / 2
	for index := range 2 {
		readers := part(t, p, index, 2)
		if len(readers) != half {
			t.Fatal("uneven split")
		}
		for _, r := range readers {
			if bySlot[r.Slot] != r {
				t.Fatal("duplicate or changed plan")
			}
			delete(bySlot, r.Slot)
		}
	}
	if len(bySlot) != 0 {
		t.Fatal("missing readers")
	}
}

func TestGatewayProfiles(t *testing.T) {
	t.Parallel()
	for _, profile := range []workload.Profile{workload.G0, workload.G1} {
		for _, proto := range []workload.Protocol{workload.TCP, workload.WS, workload.Mixed} {
			checkGateway(t, profile, proto)
		}
	}
}

func checkGateway(t *testing.T, profile workload.Profile, proto workload.Protocol) {
	t.Helper()
	c := config(profile, 32, 1)
	c.Protocol = proto
	if proto != workload.Mixed {
		c.Readers = 31
	}
	tcp := 0
	keys := map[int64]bool{}
	for _, r := range part(t, plan(t, c), 0, 1) {
		if r.Gate != 0 || proto != workload.Mixed && r.Protocol != proto {
			t.Fatal("bad transport")
		}
		if r.Protocol == workload.TCP {
			tcp++
		}
		if profile == workload.G0 && (r.RoomID != 0 || r.DetailPeriod != 0) {
			t.Fatal("G0 issued business traffic")
		}
		keys[r.RoomID] = true
	}
	if proto == workload.Mixed && tcp != 16 {
		t.Fatal("mixed protocol imbalance")
	}
	if profile == workload.G1 && len(keys) != c.Readers {
		t.Fatal("wrong partial key coverage")
	}
}

type path struct {
	gate     int
	protocol workload.Protocol
}

func TestStripedKeysAndPaths(t *testing.T) {
	t.Parallel()
	for _, gates := range []int{1, 2, 4} {
		for _, n := range []int{32, 34, 254, 256, 258, 510, 512, 2048} {
			checkDistribution(t, config(workload.S, n, gates))
		}
	}
	checkDistribution(t, config(workload.G1, 512, 1))
}

func checkDistribution(t *testing.T, c workload.Config) {
	t.Helper()
	p := plan(t, c)
	rooms := p.Rooms()
	if len(rooms) != 257 || rooms[256].Kind != workload.Control {
		t.Fatal("wrong control plan")
	}
	perKey := make(map[int64]map[path]int)
	var shards [4]map[path]int
	for i := range shards {
		shards[i] = map[path]int{}
	}
	for i, room := range rooms[:256] {
		if room.ID != base+int64(i) || room.ID == rooms[256].ID {
			t.Fatal("keys not interleaved")
		}
		perKey[room.ID] = map[path]int{}
	}
	counts := make([]int, c.Gates)
	tcp := 0
	for _, r := range part(t, p, 0, 1) {
		if perKey[r.RoomID] == nil || r.Kind != workload.Uniform || r.DetailPeriod != time.Second {
			t.Fatal("invalid uniform target")
		}
		if r.Protocol == workload.TCP {
			tcp++
		} else if r.Protocol != workload.WS {
			t.Fatal("invalid transport")
		}
		counts[r.Gate]++
		k := path{r.Gate, r.Protocol}
		perKey[r.RoomID][k]++
		shards[r.RoomID%4][k]++
	}
	if slices.Max(counts)-slices.Min(counts) > 1 || tcp != c.Readers/2 {
		t.Fatal("unbalanced remainder")
	}
	for _, paths := range perKey {
		n := 0
		for _, count := range paths {
			n += count
		}
		if n < c.Readers/256 || n > (c.Readers+255)/256 || len(paths) != min(n, 2*c.Gates) {
			t.Fatal("path or key imbalance")
		}
	}
	for _, paths := range shards {
		if len(paths) != 2*c.Gates {
			t.Fatal("shard bound to gate or protocol")
		}
	}
}

func TestHalfHotLeavesOtherKeysAndControlSeparate(t *testing.T) {
	t.Parallel()
	for _, n := range []int{32, 510, 512, 526, 1024, 2048, 4080} {
		checkSkew(t, n)
	}
}

func checkSkew(t *testing.T, n int) {
	t.Helper()
	p := plan(t, config(workload.SSkew, n, 4))
	rooms := p.Rooms()
	counts := map[int64]int{}
	hotPaths := map[path]int{}
	secondary := map[int64]map[path]bool{}
	tcp := 0
	for _, r := range part(t, p, 0, 1) {
		if r.Protocol == workload.TCP {
			tcp++
		}
		if r.Kind == workload.Hot {
			hotPaths[path{r.Gate, r.Protocol}]++
		} else {
			if secondary[r.RoomID] == nil {
				secondary[r.RoomID] = map[path]bool{}
			}
			secondary[r.RoomID][path{r.Gate, r.Protocol}] = true
		}
		if (r.Kind == workload.Hot) != (r.RoomID == base) || r.DetailPeriod != time.Second {
			t.Fatal("wrong hot reader")
		}
		counts[r.RoomID]++
	}
	if len(rooms) != 257 || rooms[0].Kind != workload.Hot || counts[base] != n/2 || tcp != n/2 || len(hotPaths) != 8 || counts[rooms[256].ID] != 0 {
		t.Fatal("wrong skew or control")
	}
	for _, hits := range hotPaths {
		if hits < n/16 || hits > (n+15)/16 {
			t.Fatalf("hot paths unbalanced for %d readers", n)
		}
	}
	for _, room := range rooms[1:256] {
		if k := counts[room.ID]; k < n/2/255 || k > (n/2+254)/255 || len(secondary[room.ID]) != min(k, 8) {
			t.Fatal("skew on secondary keys")
		}
	}
}
