-- Non-conversational approvals retain their existing owner and cluster scope.
ALTER TABLE ai_approvals ADD COLUMN scale_session_hash BYTEA
    CHECK (octet_length(scale_session_hash) = 32);
