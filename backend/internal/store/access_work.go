package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/accesswire"
)

var ErrAccessLease = errors.New("access lease unavailable or stale")

// BlockAccess invalidates observed readiness immediately on a failed admission,
// ownership or identity check. No free-form agent or API error is persisted.
func (s *AccessStore) BlockAccess(ctx context.Context, req accesswire.SyncRequest, reason string) error {
	switch reason {
	case "catalog", "agent", "credential", "capacity", "ownership":
	default:
		return ErrAccessStale
	}
	tag, err := s.pool.Exec(ctx, `UPDATE access_work w SET state='blocked',failure=$4,
        retry_at=clock_timestamp()+interval '5 seconds',lease_id=NULL,lease_until=NULL,lease_owner=NULL
      FROM access_targets t,access_state st
      WHERE w.target_id=$1 AND w.generation=$2 AND t.target_id=w.target_id AND t.generation=w.generation
      AND t.desired_revision=w.revision AND st.installation_id::text=$3 AND st.pilot_enabled AND t.mode='managed'
      AND ($5='' OR (w.lease_id::text=$5 AND w.lease_until>clock_timestamp()))`, req.TargetID, req.Generation, req.InstallationID, reason, req.LeaseID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAccessLease
	}
	return nil
}

// SyncAccess fences leases and observations against the current intent under
// the policy write lock. Polling performs a periodic full comparison even if
// no administrator has changed a grant. Never send partial intent on error.
func (s *AccessStore) SyncAccess(ctx context.Context, req accesswire.SyncRequest, peer string) (accesswire.SyncResponse, error) {
	var out accesswire.SyncResponse
	var stale bool
	err := s.writeShadow(ctx, "", func(tx pgx.Tx, _ int64, now time.Time) error {
		var digest string
		var ready bool
		t := access.Target{ID: req.TargetID, Generation: req.Generation, Marker: req.Marker, Current: true}
		err := tx.QueryRow(ctx, `SELECT w.revision,w.digest,e.expires_at>clock_timestamp(),e.renew_at<=clock_timestamp()
          FROM access_targets t JOIN access_enrollments e USING(target_id,generation)
          JOIN access_work w USING(target_id,generation) CROSS JOIN access_state st
          WHERE t.target_id=$1 AND t.generation=$2 AND t.marker=$3 AND t.desired_revision=w.revision
            AND st.installation_id::text=$4 AND st.pilot_enabled AND t.mode='managed'
            AND e.origin=$5 AND e.request_username=$6 AND e.catalog_digest=$7 AND e.guard_digest=$8
          FOR UPDATE OF w`, t.ID, t.Generation, t.Marker, req.InstallationID, req.Origin, req.RequestSA,
			accesswire.CatalogDigest(req.Catalog), req.GuardDigest).Scan(&t.Revision, &digest, &ready, &out.RenewToken)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAccessStale
		}
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
		snap, err := ReadShadowSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		desired, err := access.Desired(snap, t, now)
		if err != nil {
			return err
		}
		observed := make([]accesswire.Entry, len(desired.Bindings))
		for i, b := range desired.Bindings {
			observed[i] = b.Entry
		}
		if accesswire.CatalogDigest(observed) != accesswire.CatalogDigest(req.Catalog) {
			return ErrAccessStale
		}
		if digest != "" && digest != desired.Digest {
			// Expiry can change intent without a policy write. Retire the old lease.
			if err := advanceShadow(ctx, tx, []access.Target{t}); err != nil {
				return err
			}
			if req.LeaseID != "" {
				stale = true
				return nil
			}
			t.Revision = snap.Revision + 1
			desired.Revision = t.Revision
			desired.Digest = desired.ComputeDigest()
		}
		if req.LeaseID != "" {
			if req.Status != accesswire.StatusReady || req.AppliedRevision != t.Revision || req.AppliedDigest != desired.Digest {
				return ErrAccessLease
			}
			tag, err := tx.Exec(ctx, `UPDATE access_work SET state='observed',observed_at=clock_timestamp(),observed_by=$5,
              failure='',retry_at=NULL,lease_id=NULL,lease_until=NULL,lease_owner=NULL
              WHERE target_id=$1 AND generation=$2 AND revision=$3 AND lease_id::text=$4 AND lease_owner=$5
                AND digest=$6 AND lease_until>clock_timestamp()`, t.ID, t.Generation, t.Revision, req.LeaseID, peer, desired.Digest)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrAccessLease
			}
			return nil
		}
		out.LeaseID = uuid.NewString()
		tag, err := tx.Exec(ctx, `UPDATE access_work SET state='offered',digest=$4,lease_id=$5,lease_owner=$6,
           lease_until=clock_timestamp()+interval '30 seconds'
           WHERE target_id=$1 AND generation=$2 AND revision=$3
           AND (lease_until IS NULL OR lease_until<=clock_timestamp())
           AND (retry_at IS NULL OR retry_at<=clock_timestamp())`, t.ID, t.Generation, t.Revision, desired.Digest, out.LeaseID, peer)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrAccessLease
		}
		out.Desired = desired
		return nil
	})
	if err != nil {
		return accesswire.SyncResponse{}, err
	}
	if stale {
		return accesswire.SyncResponse{}, ErrAccessLease
	}
	return out, nil
}
