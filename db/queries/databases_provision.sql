-- Guarded status changes for the lifecycle jobs.

-- name: TransitionDatabaseStatus :execrows
-- Moves a database to a new status only if it is in one of the expected ones.
-- Zero rows means somebody else changed it first (for example the panel marked
-- it 'deleting' while a create ran): the caller must not overwrite that.
UPDATE databases
-- A pending password rotation (databases.error holds the marker text, which
-- MUST equal dbmgr.RotationMarker; a test pins it) survives every status change:
-- the row holds a password the database does not accept yet, and only
-- ApplyAppPassword plus ClearDatabaseRotationMarker may forget that.
SET status = @to_status::text,
    error = CASE WHEN error = 'Password rotation is pending: the new password is saved but not yet applied. It is being retried.'
                 THEN error ELSE sqlc.narg('error')::text END,
    updated_at = now()
WHERE id = @id AND status = ANY(@from_statuses::text[]);

-- name: SwitchDatabaseNames :execrows
-- The one statement that makes a renamed database the real one: the new
-- container and volume names and the role family, and the status back to ready,
-- only while the row is still 'renaming' (so a second attempt or a panel change
-- never applies it twice). A pending rotation marker survives, as in
-- TransitionDatabaseStatus.
UPDATE databases
SET container_name = @container_name::text,
    volume_name = @volume_name::text,
    role_prefix = @role_prefix::text,
    status = 'ready',
    error = CASE WHEN error = 'Password rotation is pending: the new password is saved but not yet applied. It is being retried.'
                 THEN error ELSE NULL END,
    updated_at = now()
WHERE id = @id AND status = 'renaming';
