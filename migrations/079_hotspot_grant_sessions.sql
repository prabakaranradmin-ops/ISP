-- +goose Up
-- A voucher's usage is every session it authorised — FR-HSP-001, MDS §4.23.
--
-- hotspot_grants.bytes_used was assigned the running total of whichever
-- session last sent accounting. That is right within one session, whose
-- counters only grow, and wrong across sessions: a device holds a grant for
-- hours and reconnects whenever its Wi-Fi drops, the phone sleeps, or the
-- success page's "turn Wi-Fi off and on" is followed, and each new session's
-- counters start again at zero. Every reconnection reset the voucher's usage,
-- so a 1 GB voucher never reached its cap as long as no single session did.
-- Usage was also written to every live grant of the MAC, so a device that
-- redeemed a second voucher spent both on the same traffic.
--
-- Each session's own total is kept here, against the one grant it was
-- authorised by, and bytes_used is their sum.

CREATE TABLE IF NOT EXISTS hotspot_grant_sessions (
    grant_id      BIGINT       NOT NULL REFERENCES hotspot_grants(id) ON DELETE CASCADE,
    -- A session is its NAS and its Acct-Session-Id (radius.SessionRef).
    nas_ip        TEXT         NOT NULL,
    session_id    VARCHAR(255) NOT NULL,
    -- The highest running total the session reported. Highest, not latest:
    -- a session's counters only grow, so a smaller one is a record that
    -- arrived late.
    bytes         BIGINT       NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    first_seen_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (grant_id, nas_ip, session_id)
);

COMMENT ON TABLE hotspot_grant_sessions IS
    'FR-HSP-001: each RADIUS session a hotspot grant authorised, with the '
    'usage it reported. hotspot_grants.bytes_used is the sum of these.';

-- What grants already counted becomes the session that counted it, so no
-- voucher loses usage it has already been charged.
INSERT INTO hotspot_grant_sessions (grant_id, nas_ip, session_id, bytes, first_seen_at, last_seen_at)
SELECT id, COALESCE(host(nas_ip_address), ''), COALESCE(session_id, ''), bytes_used,
       COALESCE(last_seen_at, granted_at), COALESCE(last_seen_at, granted_at)
  FROM hotspot_grants
 WHERE session_id IS NOT NULL OR bytes_used > 0
ON CONFLICT DO NOTHING;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'bss_app') THEN
        -- No DELETE, as for hotspot_grants: a grant's sessions go when the
        -- grant does.
        GRANT SELECT, INSERT, UPDATE ON hotspot_grant_sessions TO bss_app;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- bytes_used already holds each grant's total, which is what the older code
-- reads.
DROP TABLE IF EXISTS hotspot_grant_sessions;
