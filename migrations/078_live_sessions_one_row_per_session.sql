-- +goose Up
-- One live_sessions row per session, not per subscriber — DDS §5.9, FR-AAA-003.
--
-- The table was keyed on subscriber_id, on the premise that a subscriber
-- holds one connection at a time. They need not: a MikroTik serves PPPoE and
-- the hotspot from one box, so a registered phone joins beside the home
-- router, and since migration 077 a subscriber can pay for a second line.
-- The second connection's Accounting-Start overwrote the first's row, and
-- its Accounting-Stop deleted the row, so a subscriber whose phone left the
-- hotspot read as offline everywhere while their home line ran on: the
-- dashboard, the directory, the Sessions screen, the portal. "Online" is
-- also what a status change checks before it sends a disconnect, so hard
-- suspending that subscriber left the home line at full service.
--
-- A session is its NAS and its Acct-Session-Id (radius.SessionRef), so that
-- is the key. The device columns let a router redialling after a lost
-- Accounting-Stop replace its own old row, as the subscriber key used to.

ALTER TABLE live_sessions DROP CONSTRAINT live_sessions_pkey;

-- One row per subscriber existed, so a (nas_ip, session_id) pair can repeat
-- only where a NAS gave one id to two subscribers before the older row aged
-- out. The older one is the session that ended.
DELETE FROM live_sessions a
 USING live_sessions b
 WHERE a.nas_ip = b.nas_ip AND a.session_id = b.session_id
   AND (a.started_at, a.subscriber_id) < (b.started_at, b.subscriber_id);

ALTER TABLE live_sessions ADD PRIMARY KEY (nas_ip, session_id);

-- The device behind the session, as subscriber_session_history records it
-- (migration 077): '' when the NAS sent nothing MAC-shaped.
ALTER TABLE live_sessions
    ADD COLUMN IF NOT EXISTS device_mac TEXT    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS mab        BOOLEAN NOT NULL DEFAULT FALSE;

-- Every reader asks by subscriber, newest session first.
CREATE INDEX IF NOT EXISTS idx_live_sessions_subscriber
    ON live_sessions (subscriber_id, started_at DESC);

-- +goose Down
-- Back to one row per subscriber: the newest session of each is kept.
DELETE FROM live_sessions a
 USING live_sessions b
 WHERE a.subscriber_id = b.subscriber_id
   AND (a.started_at, a.nas_ip, a.session_id) < (b.started_at, b.nas_ip, b.session_id);

DROP INDEX IF EXISTS idx_live_sessions_subscriber;
ALTER TABLE live_sessions DROP CONSTRAINT live_sessions_pkey;
ALTER TABLE live_sessions
    DROP COLUMN IF EXISTS mab,
    DROP COLUMN IF EXISTS device_mac;
ALTER TABLE live_sessions ADD PRIMARY KEY (subscriber_id);
