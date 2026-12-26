package loadcmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/go-pantheon/roma/tools/formal/prepare"
	"github.com/go-pantheon/roma/tools/formal/workload"
)

type roomQuery struct {
	Room  int64         `json:"room"`
	Owner int64         `json:"owner"`
	Kind  workload.Kind `json:"kind"`
}

type fixture struct {
	Room      int64 `json:"room"`
	Owner     int64 `json:"owner"`
	Type      int64 `json:"type"`
	Created   int64 `json:"created"`
	Version   int64 `json:"version"`
	Open      bool  `json:"open"`
	Sole      bool  `json:"sole"`
	Directory bool  `json:"directory"`
}

func (f fixture) valid(room int64) bool {
	return f.Room == room && f.Owner > 0 && f.Type == 4 && f.Created > 0 && f.Version == 1 && f.Open && f.Sole && f.Directory
}

func (f fixture) receipt() prepare.Receipt {
	return prepare.Receipt{RoomID: f.Room, OwnerUID: f.Owner, RoomType: f.Type, CreatedAt: f.Created, Version: f.Version, Open: f.Open, SoleOwner: f.Sole, Directory: f.Directory}
}

// Bind the witnessed setup to this run and exact workload, including the
// control room. Only the controller carries this receipt between processes.
func batchID(run string, c workload.Config, rooms []fixture) string {
	encoded, err := json.Marshal([]any{run, c, rooms})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

type completion struct {
	Batch string `json:"batch"`
	summary
}

type commit struct {
	Saved bool      `json:"saved"`
	Rooms []fixture `json:"rooms"`
}

func (j *job) finish(ctx context.Context, batch string, rooms []fixture) error {
	j.Stage = "finish"
	ack, err := exchange[commit](ctx, j.pipe, "finish", completion{Batch: batch, summary: j.summary})
	if err != nil {
		return err
	}
	if !ack.Saved || !slices.Equal(rooms, ack.Rooms) {
		return errProtocol
	}
	j.Stage = "done"
	return nil
}

func (j *job) setup(ctx context.Context) error {
	j.Stage = "prepare"
	c, err := exchange[workload.Config](ctx, j.pipe, "prepare", struct{}{})
	if err != nil {
		return err
	}
	plan, err := newPlan(c)
	if err != nil {
		return err
	}
	keys, err := j.credentials(ctx)
	if err != nil {
		return err
	}
	j.Stage = "create"
	rooms := plan.Rooms()
	observed := make([]fixture, 0, len(rooms))
	owners := make(map[int64]bool, len(rooms))
	witness := func(ctx context.Context, room workload.Room, uid int64) (prepare.Receipt, error) {
		j.Stage = "witness"
		if len(observed) >= len(rooms) || rooms[len(observed)] != room || uid <= 0 || owners[uid] {
			return prepare.Receipt{}, j.invalid()
		}
		f, err := exchange[fixture](ctx, j.pipe, "witness", roomQuery{Room: room.ID, Owner: uid, Kind: room.Kind})
		if err != nil {
			return prepare.Receipt{}, err
		}
		if !f.valid(room.ID) || f.Owner != uid {
			return prepare.Receipt{}, j.invalid()
		}
		owners[uid] = true
		observed = append(observed, f)
		j.Stage = "create"
		return f.receipt(), nil
	}
	confirmed, err := j.prepare(ctx, plan, keys, witness)
	j.Rooms = len(confirmed)
	if err != nil {
		return err
	}
	if len(confirmed) != len(rooms) || len(observed) != len(rooms) {
		return errProtocol
	}
	for i, f := range observed {
		if f.receipt() != confirmed[i] {
			return errProtocol
		}
	}
	return j.finish(ctx, batchID(j.Run, c, observed), observed)
}
