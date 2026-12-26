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
