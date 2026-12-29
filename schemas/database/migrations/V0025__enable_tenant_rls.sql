-- Row-Level Security: enable tenant isolation
-- Migration: V0025
-- Concern: Activate the V0024 policies on all 7 protected tables. Every read by
--          a desirelines_ro_grp login (apigateway, reader) is now limited to
--          app.current_user_id and returns zero rows when it is unset.
--
-- Requires apigateway builds that set app.current_user_id per transaction.
-- Older builds do not fail: they silently serve empty data.
--
-- Deliberately ENABLE without FORCE: table-owner visibility is required by
-- SECURITY DEFINER purges and operator inventory. Rollback and verification:
-- docs/guides/postgres-rls.md.
--
-- Catalog-only change. It needs a brief exclusive lock on every table, taken in
-- the application's order (connection, mapping, activity, then fences and child
-- rows) so it cannot deadlock with activity saves or deletes. All tables switch
-- in one transaction: a lock timeout changes nothing, so retry it.

SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

ALTER TABLE desirelines.activity_connection_generations ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_external_ids ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activities ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_deletion_fences ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.deleted_activities ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_routes ENABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_regions ENABLE ROW LEVEL SECURITY;

RESET ROLE;
