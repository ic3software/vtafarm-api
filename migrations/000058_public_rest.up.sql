ALTER TABLE setup_sessions
    ADD COLUMN public_rest_state text NOT NULL DEFAULT ''
        CHECK (public_rest_state IN ('', 'enabling', 'disabling', 'enable_failed', 'disable_failed')),
    ADD COLUMN public_rest_enable_after timestamptz;

CREATE INDEX setup_sessions_public_rest_pending ON setup_sessions (id)
    WHERE public_rest_state IN ('enabling', 'disabling');
