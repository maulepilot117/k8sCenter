package store

import (
	"context"
	"fmt"
)

// passkey_purge.go — expiry cleanup for passkey state (passkey plan KTD22).
// main.go calls PurgeExpired every minute, next to the step-up grant purge.
// Expiry is compared with the database clock.

// EnrollmentLinkRetention is how long a used, superseded or expired
// enrollment link is kept for audit and support before it is deleted.
const EnrollmentLinkRetention = "30 days"

// PasskeyPurgeResult counts what one purge deleted.
type PasskeyPurgeResult struct {
	Ceremonies int64
	Links      int64
}

// PurgeExpired deletes expired ceremonies, and enrollment links that were
// used, superseded or expired more than EnrollmentLinkRetention ago. Active
// links and passkeys are never touched.
func (s *PasskeyStore) PurgeExpired(ctx context.Context) (PasskeyPurgeResult, error) {
	var res PasskeyPurgeResult
	tag, err := s.pool.Exec(ctx, `DELETE FROM webauthn_ceremonies WHERE expires_at <= now()`)
	if err != nil {
		return res, fmt.Errorf("purging expired ceremonies: %w", err)
	}
	res.Ceremonies = tag.RowsAffected()

	tag, err = s.pool.Exec(ctx, `
DELETE FROM enrollment_links
 WHERE used_at < now() - interval '`+EnrollmentLinkRetention+`'
    OR superseded_at < now() - interval '`+EnrollmentLinkRetention+`'
    OR expires_at < now() - interval '`+EnrollmentLinkRetention+`'`)
	if err != nil {
		return res, fmt.Errorf("purging old enrollment links: %w", err)
	}
	res.Links = tag.RowsAffected()
	return res, nil
}
