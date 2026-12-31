CREATE TABLE IF NOT EXISTS settlement_scope (
 singleton boolean PRIMARY KEY CHECK (singleton), scope text NOT NULL
);
CREATE TABLE IF NOT EXISTS pvp_settlements (
 match_id bigint PRIMARY KEY, terms jsonb NOT NULL, evidence_key text UNIQUE NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','settled','cancelled','revoking','arbitration')),
 created_at timestamptz NOT NULL DEFAULT now(), checked_at timestamptz NOT NULL DEFAULT now(),
 result jsonb, digest text,
 CHECK ((state='settled')=(result IS NOT NULL) AND (state='settled')=(digest IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS pvp_pending ON pvp_settlements(checked_at,match_id) WHERE state IN ('pending','revoking');
CREATE TABLE IF NOT EXISTS payment_intents (
 store text NOT NULL, trans_id text NOT NULL, uid bigint NOT NULL, product bigint NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','settled','cancelled','arbitration')),
 created_at timestamptz NOT NULL DEFAULT now(), digest text, PRIMARY KEY(store,trans_id),
 CHECK ((state='settled')=(digest IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS payment_pending ON payment_intents(created_at) WHERE state='pending';
CREATE TABLE IF NOT EXISTS settlement_outbox (
 source text NOT NULL, business_id text NOT NULL, uid bigint NOT NULL,
 points bigint NOT NULL DEFAULT 0, entitlement jsonb,
 checked_at timestamptz NOT NULL DEFAULT now(), delivered boolean NOT NULL DEFAULT false,
 PRIMARY KEY(source,business_id,uid),
 CHECK ((source='pvp')=(entitlement IS NULL))
);
CREATE INDEX IF NOT EXISTS settlement_delivery ON settlement_outbox(checked_at) WHERE NOT delivered;
CREATE TABLE IF NOT EXISTS settlement_receipts (
 source text NOT NULL, business_id text NOT NULL, uid bigint NOT NULL,
 points bigint NOT NULL, entitlement jsonb,
 PRIMARY KEY(source,business_id,uid)
);
CREATE TABLE IF NOT EXISTS settlement_projection (
 uid bigint PRIMARY KEY, points numeric NOT NULL, cents numeric NOT NULL
);
CREATE TABLE IF NOT EXISTS payment_deliveries (
 seq bigserial UNIQUE NOT NULL,
 scope text NOT NULL CHECK (scope <> ''),
 store text NOT NULL CHECK (store <> ''),
 trans_id text NOT NULL CHECK (trans_id <> ''),
 uid bigint NOT NULL CHECK (uid > 0),
 product bigint NOT NULL CHECK (product > 0),
 cents bigint NOT NULL CHECK (cents > 0),
 prize jsonb NOT NULL,
 digest text NOT NULL CHECK (digest <> ''),
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','delivered','blocked','quarantined')),
 state_version bigint NOT NULL DEFAULT 1 CHECK (state_version > 0),
 block_reason text,
 blocked_since timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(),
 delivered_at timestamptz,
 proof_version bigint,
 proof_epoch bigint,
 proof_boot_id text,
 proof_activation_id text,
 PRIMARY KEY(scope,store,trans_id),
 CHECK (
  (state='pending' AND delivered_at IS NULL AND proof_version IS NULL AND proof_epoch IS NULL AND proof_boot_id IS NULL AND proof_activation_id IS NULL AND block_reason IS NULL AND blocked_since IS NULL)
  OR
  (state='delivered' AND delivered_at IS NOT NULL AND proof_version IS NOT NULL AND proof_version > 0 AND proof_epoch IS NOT NULL AND proof_epoch > 0 AND proof_boot_id IS NOT NULL AND proof_boot_id <> '' AND proof_activation_id IS NOT NULL AND proof_activation_id <> '' AND block_reason IS NULL AND blocked_since IS NULL)
  OR
  (state IN ('blocked','quarantined') AND delivered_at IS NULL AND proof_version IS NULL AND proof_epoch IS NULL AND proof_boot_id IS NULL AND proof_activation_id IS NULL AND block_reason IN ('invalid_prize','unknown_item','capacity','apply_failed','proof_conflict','corrupt_row') AND blocked_since IS NOT NULL)
 )
);
CREATE INDEX IF NOT EXISTS payment_deliveries_pending ON payment_deliveries(scope,uid,seq) WHERE state='pending';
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
