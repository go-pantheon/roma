package guild

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
)

const (
	defaultSearchLimit = 20
	maxSearchLimit     = 50
)

// DirectoryEntry is the public, sanitized guild summary stored in the
// independent directory projection (never in MongoDB non-_id scans).
type DirectoryEntry struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	LeaderUID   int64  `json:"leader_uid"`
	MemberCount uint32 `json:"member_count"`
	MaxMembers  uint32 `json:"max_members"`
	Version     int64  `json:"version"`
}

func entryFromState(s State) DirectoryEntry {
	return DirectoryEntry{
		ID:          s.ID,
		Name:        s.Name,
		LeaderUID:   s.Leader,
		MemberCount: uint32(len(s.Members)),
		MaxMembers:  uint32(s.effectiveMaxMembers()),
		Version:     s.Version,
	}
}

// Directory abstracts the independent guild directory projection.
type Directory interface {
	Upsert(ctx context.Context, entry DirectoryEntry) error
	Remove(ctx context.Context, id int64) error
	Search(ctx context.Context, query string, limit int) ([]DirectoryEntry, error)
}

func clampSearchLimit(limit int) int {
	if limit <= 0 {
		return defaultSearchLimit
	}
	if limit > maxSearchLimit {
		return maxSearchLimit
	}
	return limit
}

func matchesDirectoryQuery(e DirectoryEntry, qLower string) bool {
	if qLower == "" {
		return true
	}
	if strings.Contains(strings.ToLower(e.Name), qLower) {
		return true
	}
	return strconv.FormatInt(e.ID, 10) == qLower
}

// MemoryDirectory is a thread-safe in-memory Directory projection for tests and demos.
type MemoryDirectory struct {
	mu      sync.RWMutex
	entries map[int64]DirectoryEntry
}

var _ Directory = (*MemoryDirectory)(nil)

func NewMemoryDirectory() *MemoryDirectory {
	return &MemoryDirectory{entries: make(map[int64]DirectoryEntry)}
}

func (d *MemoryDirectory) Upsert(_ context.Context, entry DirectoryEntry) error {
	if entry.ID <= 0 {
		return ErrInvalid
	}
	d.mu.Lock()
	d.entries[entry.ID] = entry
	d.mu.Unlock()
	return nil
}

func (d *MemoryDirectory) Remove(_ context.Context, id int64) error {
	d.mu.Lock()
	delete(d.entries, id)
	d.mu.Unlock()
	return nil
}

func (d *MemoryDirectory) Search(_ context.Context, query string, limit int) ([]DirectoryEntry, error) {
	qLower := strings.ToLower(strings.TrimSpace(query))
	lim := clampSearchLimit(limit)
	d.mu.RLock()
	out := make([]DirectoryEntry, 0, len(d.entries))
	for _, e := range d.entries {
		if matchesDirectoryQuery(e, qLower) {
			out = append(out, e)
		}
	}
	d.mu.RUnlock()
	slices.SortFunc(out, func(a, b DirectoryEntry) int {
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > lim {
		out = out[:lim]
	}
	return out, nil
}

// RedisDirectory stores guild directory summaries in a single scoped Redis hash
// (no MongoDB collection scans).
type RedisDirectory struct {
	client redis.Cmdable
	key    string
}

var _ Directory = (*RedisDirectory)(nil)

func NewRedisDirectory(client redis.Cmdable, scope string) *RedisDirectory {
	return &RedisDirectory{
		client: client,
		key:    "pantheon:guild:dir:" + scope,
	}
}

func (d *RedisDirectory) Upsert(ctx context.Context, entry DirectoryEntry) error {
	if d == nil || d.client == nil || entry.ID <= 0 {
		return ErrInvalid
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return d.client.HSet(ctx, d.key, strconv.FormatInt(entry.ID, 10), raw).Err()
}

func (d *RedisDirectory) Remove(ctx context.Context, id int64) error {
	if d == nil || d.client == nil || id <= 0 {
		return ErrInvalid
	}
	return d.client.HDel(ctx, d.key, strconv.FormatInt(id, 10)).Err()
}

func (d *RedisDirectory) Search(ctx context.Context, query string, limit int) ([]DirectoryEntry, error) {
	if d == nil || d.client == nil {
		return nil, ErrInvalid
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	lim := clampSearchLimit(limit)
	vals, err := d.client.HGetAll(ctx, d.key).Result()
	if err != nil {
		return nil, err
	}
	out := make([]DirectoryEntry, 0, len(vals))
	for _, raw := range vals {
		var e DirectoryEntry
		if json.Unmarshal([]byte(raw), &e) != nil || e.ID <= 0 {
			continue
		}
		if matchesDirectoryQuery(e, qLower) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b DirectoryEntry) int {
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > lim {
		out = out[:lim]
	}
	return out, nil
}

// SetDirectory attaches the optional guild directory projection.
func (r *Runtime) SetDirectory(dir Directory) {
	if r == nil {
		return
	}
	r.dirMu.Lock()
	r.directory = dir
	r.dirMu.Unlock()
}

// SetAuthoritativeReader installs an optional _id-only authoritative state
// reader used to verify and self-heal directory search hits.
func (r *Runtime) SetAuthoritativeReader(fn func(ctx context.Context, id int64) (State, error)) {
	if r == nil {
		return
	}
	r.dirMu.Lock()
	r.authReader = fn
	r.dirMu.Unlock()
}

func (r *Runtime) getDirectory() Directory {
	r.dirMu.RLock()
	d := r.directory
	r.dirMu.RUnlock()
	return d
}

func (r *Runtime) getAuthoritativeReader() func(context.Context, int64) (State, error) {
	r.dirMu.RLock()
	fn := r.authReader
	r.dirMu.RUnlock()
	return fn
}

func (r *Runtime) syncDirectory(ctx context.Context, s State) {
	dir := r.getDirectory()
	if dir == nil {
		return
	}
	if s.Closed {
		_ = dir.Remove(ctx, s.ID)
		return
	}
	if s.Version > 0 {
		_ = dir.Upsert(ctx, entryFromState(s))
	}
}

func (r *Runtime) lookupResidentDirectoryEntry(ctx context.Context, id int64) (entry DirectoryEntry, resident, stale bool, err error) {
	if r.host.Lookup(id) == nil {
		return DirectoryEntry{}, false, false, nil
	}
	err = r.host.Do(ctx, id, func() error {
		slot := r.host.Lookup(id)
		if slot == nil || !r.validActivation(slot) {
			return nil
		}
		resident = true
		if slot.State.Closed || slot.State.Version == 0 {
			stale = true
			return nil
		}
		entry = entryFromState(slot.State)
		return nil
	})
	return entry, resident, stale, err
}

// Search queries the directory projection and verifies each candidate against
// authoritative state strictly by _id (pruning stale or closed entries).
func (r *Runtime) Search(ctx context.Context, query string, limit int) ([]DirectoryEntry, error) {
	dir := r.getDirectory()
	if dir == nil {
		return nil, nil
	}
	candidates, err := dir.Search(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	reader := r.getAuthoritativeReader()
	results := make([]DirectoryEntry, 0, len(candidates))
	for _, c := range candidates {
		// Check resident authoritative slot inside its actor (zero I/O, race-free).
		entry, resident, stale, doErr := r.lookupResidentDirectoryEntry(ctx, c.ID)
		if doErr == nil && resident {
			if stale {
				_ = dir.Remove(ctx, c.ID)
				continue
			}
			results = append(results, entry)
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if reader == nil {
			results = append(results, c)
			continue
		}
		st, err := reader(ctx, c.ID)
		if errors.Is(err, ownership.ErrClosed) || errors.Is(err, ownership.ErrMissing) {
			_ = dir.Remove(ctx, c.ID)
			continue
		}
		if err != nil {
			continue
		}
		if st.Closed || st.Version == 0 {
			_ = dir.Remove(ctx, c.ID)
			continue
		}
		results = append(results, entryFromState(st))
	}
	return results, nil
}

// SearchEncoded handles a Mod 8 v2 CSGuildSearch Protobuf payload and returns a
// sanitized SCGuildSearchReply.
func (r *Runtime) SearchEncoded(ctx context.Context, data []byte) ([]byte, error) {
	var req climsg.CSGuildSearch
	if err := proto.Unmarshal(data, &req); err != nil {
		raw, _ := proto.Marshal(&climsg.SCGuildSearchReply{Code: climsg.GuildCode_GUILD_CODE_INVALID})
		return raw, nil
	}
	if !r.dependencyHealthy() {
		raw, _ := proto.Marshal(&climsg.SCGuildSearchReply{Code: climsg.GuildCode_GUILD_CODE_UNAVAILABLE})
		return raw, nil
	}
	entries, err := r.Search(ctx, req.Query, int(req.Limit))
	if err != nil {
		return nil, err
	}
	resp := &climsg.SCGuildSearchReply{
		Code:   climsg.GuildCode_GUILD_CODE_OK,
		Guilds: make([]*climsg.GuildSummary, len(entries)),
	}
	for i, e := range entries {
		resp.Guilds[i] = &climsg.GuildSummary{
			Id:          e.ID,
			Name:        e.Name,
			LeaderUid:   e.LeaderUID,
			MemberCount: e.MemberCount,
			MaxMembers:  e.MaxMembers,
			Version:     e.Version,
		}
	}
	return proto.Marshal(resp)
}
