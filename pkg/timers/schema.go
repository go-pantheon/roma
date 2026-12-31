package timers

// TableName is the PostgreSQL table backing persistent player timers.
const TableName = "player_timers"

// Schema defines the soft-state player_timers table and its partial indexes.
// Runtime roles should receive SELECT, INSERT, and UPDATE only (never DELETE).
const Schema = `
CREATE TABLE IF NOT EXISTS public.player_timers (
    scope text NOT NULL CHECK (scope <> ''),
    sid bigint NOT NULL CHECK (sid > 0),
    uid bigint NOT NULL CHECK (uid > 0),
    kind text NOT NULL CHECK (kind <> ''),
    task_key text NOT NULL CHECK (task_key <> ''),
    due_at timestamp with time zone NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'cancelled')),
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    owner_epoch bigint NOT NULL DEFAULT 0 CHECK (owner_epoch >= 0),
    lease_until timestamp with time zone,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    created_at timestamp with time zone NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at timestamp with time zone,
    PRIMARY KEY (scope, sid, uid, kind, task_key),
    CHECK ((state = 'done') = (completed_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS player_timers_due ON public.player_timers (scope, sid, due_at, uid) WHERE (state = 'pending');
CREATE INDEX IF NOT EXISTS player_timers_player ON public.player_timers (scope, sid, uid, due_at) WHERE (state = 'pending');
`
