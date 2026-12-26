REVOKE ALL ON DATABASE postgres FROM PUBLIC;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT CONNECT ON DATABASE postgres TO pantheon, pantheon_init;
GRANT USAGE ON SCHEMA public TO pantheon, pantheon_init;
CREATE TABLE public.storage_receipt (
    singleton boolean PRIMARY KEY CHECK (singleton), run_id text NOT NULL,
    postgres_id text NOT NULL, db_oid oid NOT NULL, etcd_cluster_id numeric NOT NULL,
    mongo_id text NOT NULL
);
GRANT SELECT ON public.storage_receipt TO pantheon;
GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO pantheon;
CREATE TABLE public.schema_claim (
    run_id text NOT NULL CHECK (run_id ~ '^[0-9a-f]{32}$'),
    purpose text NOT NULL CHECK (purpose IN ('account','player')),
    db_oid oid NOT NULL, status text NOT NULL CHECK (status IN ('attempted','complete')),
    backend_pid int NOT NULL, backend_start timestamptz NOT NULL, claim_xid xid8 NOT NULL,
    users text, spaces text, PRIMARY KEY (run_id,purpose),
    CHECK (CASE WHEN purpose='player' AND status='complete'
                THEN users IS NOT NULL AND spaces IS NOT NULL AND users<>spaces
                     AND users ~ '^[0-9a-f]{32}$' AND spaces ~ '^[0-9a-f]{32}$'
                ELSE users IS NULL AND spaces IS NULL END)
);
GRANT SELECT ON public.schema_claim TO pantheon;
CREATE FUNCTION public.claim_schema(batch text, task text, target_oid oid) RETURNS boolean
LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $claim$
  WITH claimed AS (
    INSERT INTO public.schema_claim
       (run_id,purpose,db_oid,status,backend_pid,backend_start,claim_xid)
    SELECT r.run_id,task,r.db_oid,'attempted',a.pid,a.backend_start,pg_current_xact_id()
    FROM public.storage_receipt r, pg_stat_activity a
    WHERE session_user='pantheon_init' AND current_database()='postgres'
      AND a.pid=pg_backend_pid() AND a.backend_start IS NOT NULL
      AND r.run_id=batch AND r.db_oid=target_oid
      AND r.db_oid=(SELECT oid FROM pg_database WHERE datname='pantheon')
      AND r.postgres_id=(SELECT system_identifier::text FROM pg_control_system())
      AND (task='account' OR (task='player' AND EXISTS (
        SELECT FROM public.schema_claim c WHERE c.run_id=batch AND c.db_oid=target_oid
          AND c.purpose='account' AND c.status='complete')))
    ON CONFLICT DO NOTHING RETURNING 1
  ) SELECT EXISTS (SELECT FROM claimed)
$claim$;
CREATE FUNCTION public.complete_schema(batch text, task text, target_oid oid,
                                       user_id text, spaces_id text) RETURNS boolean
LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS $finish$
  WITH completed AS (
    UPDATE public.schema_claim c
    SET status='complete', users=nullif(user_id,''), spaces=nullif(spaces_id,'')
    FROM public.storage_receipt r, pg_stat_activity a
    WHERE session_user='pantheon_init' AND current_database()='postgres'
      AND r.run_id=batch AND r.db_oid=target_oid
      AND r.db_oid=(SELECT oid FROM pg_database WHERE datname='pantheon')
      AND r.postgres_id=(SELECT system_identifier::text FROM pg_control_system())
      AND c.run_id=batch AND c.db_oid=target_oid AND c.purpose=task AND c.status='attempted'
      AND c.backend_pid=a.pid AND a.pid=pg_backend_pid() AND c.backend_start=a.backend_start
      AND c.claim_xid<>pg_current_xact_id()
      AND ((task='account' AND user_id='' AND spaces_id='') OR
           (task='player' AND user_id<>spaces_id AND user_id ~ '^[0-9a-f]{32}$'
            AND spaces_id ~ '^[0-9a-f]{32}$'))
    RETURNING 1
  ) SELECT EXISTS (SELECT FROM completed)
$finish$;
REVOKE ALL ON FUNCTION public.claim_schema(text,text,oid),
    public.complete_schema(text,text,oid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.claim_schema(text,text,oid),
    public.complete_schema(text,text,oid,text,text) TO pantheon_init;
