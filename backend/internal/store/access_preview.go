package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
)

// Persist only a digest of the complete input snapshot. In addition to the
// revision, this covers local user and registry changes outside AccessStore.
type shadowPreview struct {
	Snapshot [sha256.Size]byte
	Review   access.Review
}

func shadowDigest(s access.Snapshot) ([sha256.Size]byte, error) {
	raw, err := json.Marshal(s)
	return sha256.Sum256(raw), err
}

func (s *AccessStore) PreviewShadow(ctx context.Context, actor string, c access.Change) (access.Review, error) {
	if actor == "" {
		return access.Review{}, ErrAccessActor
	}
	var out access.Review
	err := s.writeShadow(ctx, actor, func(tx pgx.Tx, rev int64, now time.Time) error {
		snap, err := ReadShadowSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		managed, err := managedCapacityTargets(ctx, tx)
		if err != nil {
			return err
		}
		out, err = access.PreviewShadow(snap, actor, c, now, managed...)
		if err != nil {
			return err
		}
		if err := validateSuspensions(ctx, tx, snap, c); err != nil {
			return err
		}
		digest, err := shadowDigest(snap)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(shadowPreview{digest, out})
		if err != nil {
			return err
		}
		if len(encoded) > 1<<20 {
			return access.ErrInvalidChange
		}
		if _, err := tx.Exec(ctx, "DELETE FROM access_previews WHERE expires_at <= $1", now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO access_previews(id,actor,revision,expires_at,review)
            VALUES($1,$2,$3,$4,$5)`, out.ID, actor, rev, out.ExpiresAt, encoded)
		return err
	})
	if err != nil {
		return access.Review{}, err
	}
	return out, nil
}

func validateSuspensions(ctx context.Context, tx pgx.Tx, snap access.Snapshot, change access.Change) error {
	if len(change.Suspend) == 0 && len(change.Administrators) == 0 {
		return nil
	}
	if !snap.Managed && len(change.Administrators) > 0 {
		return access.ErrInvalidChange
	}
	excluded, promoted := []string{}, []string{}
	for _, p := range snap.Principals {
		if p.Provider != "local" {
			continue
		}
		for _, edit := range change.Suspend {
			if edit.PrincipalID == p.ID {
				p.Suspended = edit.Suspend
			}
		}
		if p.Suspended {
			excluded = append(excluded, p.Subject)
		}
		for _, edit := range change.Administrators {
			if edit.PrincipalID != p.ID {
				continue
			}
			if edit.Action == "promote" {
				promoted = append(promoted, p.Subject)
			} else {
				excluded = append(excluded, p.Subject)
			}
		}
	}
	return checkShadowAdminSuspensions(ctx, tx, excluded, promoted, snap.Managed)
}

// CommitShadow accepts only the persisted actor-bound preview. A retry uses
// the same request and preview IDs even after expiration or later changes.
func (s *AccessStore) CommitShadow(ctx context.Context, actor, previewID, requestID string) (int64, error) {
	if actor == "" {
		return 0, ErrAccessActor
	}
	if uuid.Validate(previewID) != nil || uuid.Validate(requestID) != nil {
		return 0, access.ErrInvalidChange
	}
	var result int64
	err := s.writeShadow(ctx, actor, func(tx pgx.Tx, rev int64, now time.Time) error {
		var same bool
		err := tx.QueryRow(ctx, `SELECT revision,request_id=$2 AND preview_id=$3 FROM access_changes
            WHERE actor=$1 AND (request_id=$2 OR preview_id=$3) ORDER BY revision LIMIT 1`, actor, requestID, previewID).Scan(&result, &same)
		if err == nil {
			if !same {
				return ErrAccessConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var saved shadowPreview
		err = tx.QueryRow(ctx, `SELECT review FROM access_previews
            WHERE id=$1 AND actor=$2 AND revision=$3 AND expires_at>$4`, previewID, actor, rev, now).Scan(&saved)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAccessStale
		}
		if err != nil {
			return err
		}
		// Pin independently mutable registry and account rows until commit.
		if _, err := tx.Exec(ctx, `SELECT u.id FROM local_users u JOIN access_principals p
            ON p.provider='local' AND p.subject=u.id ORDER BY u.id FOR SHARE OF u`); err != nil {
			return err
		}
		for _, t := range saved.Review.Targets {
			if t.Current {
				if err := verifyShadowRegistry(ctx, tx, t); err != nil {
					return err
				}
			}
		}
		snap, err := ReadShadowSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		digest, err := shadowDigest(snap)
		if err != nil {
			return err
		}
		if digest != saved.Snapshot {
			return ErrAccessStale
		}
		if err := validateSuspensions(ctx, tx, snap, saved.Review.Change); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if !now.Before(saved.Review.ExpiresAt) {
			return ErrAccessStale
		}
		if err := applyShadowChange(ctx, tx, saved.Review, now, snap); err != nil {
			return err
		}
		// Re-read what PostgreSQL actually stored under the revision fence.
		// This also protects commits of previews made before pilot enrollment.
		managed, err := managedCapacityTargets(ctx, tx)
		if err != nil {
			return err
		}
		if len(managed) > 0 {
			applied, err := ReadShadowSnapshot(ctx, tx)
			if err != nil {
				return err
			}
			if err := access.CheckManagedCapacity(applied, managed, now); err != nil {
				return err
			}
		}
		result = rev + 1
		_, err = tx.Exec(ctx, `INSERT INTO access_changes(actor,request_id,preview_id,revision,committed_at,review)
            VALUES($1,$2,$3,$4,$5,$6)`, actor, requestID, previewID, result, now, saved.Review)
		if err != nil {
			return err
		}
		return advanceShadow(ctx, tx, saved.Review.Targets)
	})
	if err != nil {
		return 0, err
	}
	return result, nil
}

func applyShadowChange(ctx context.Context, tx pgx.Tx, r access.Review, now time.Time, snap access.Snapshot) error {
	c := r.Change
	b := &pgx.Batch{}
	for _, g := range c.CreateGroups {
		b.Queue("INSERT INTO access_groups(id,provider,instance,name) VALUES ($1,$2,$3,$4)", g.ID, g.Provider, g.Instance, g.Name)
	}
	for _, m := range c.Members {
		if m.Add {
			b.Queue("INSERT INTO access_memberships(principal_id,group_id) VALUES ($1,$2)", m.PrincipalID, m.GroupID)
		} else {
			b.Queue("DELETE FROM access_memberships WHERE principal_id=$1 AND group_id=$2", m.PrincipalID, m.GroupID)
		}
	}
	for _, e := range c.Suspend {
		b.Queue("UPDATE access_principals SET suspended=$2 WHERE id=$1", e.PrincipalID, e.Suspend)
	}
	// End local step-up grants and fence sign-ins in progress. Revocation
	// of existing families also happens in this transaction (the suspension
	// trigger below, or the administrator edit itself).
	if snap.Managed && len(c.Suspend)+len(c.Administrators) > 0 {
		ids := map[string]bool{}
		for _, e := range c.Suspend {
			ids[e.PrincipalID] = true
		}
		for _, e := range c.Administrators {
			ids[e.PrincipalID] = true
		}
		for _, p := range snap.Principals {
			if p.Provider == "local" && ids[p.ID] {
				if _, err := bumpSessionEpochTx(ctx, tx, p.Subject, ""); err != nil {
					return err
				}
			}
		}
	}
	for _, edit := range c.Administrators {
		if !snap.Managed || (edit.Action != "promote" && edit.Action != "demote") {
			return access.ErrInvalidChange
		}
		// Preserve unrelated product roles. The principal UUID, account
		// and expected previous role must still match the reviewed edit.
		b.Queue(`WITH ended AS (
			UPDATE access_sessions SET revoked_at=clock_timestamp() WHERE principal_id=$1 AND revoked_at IS NULL
		)
		UPDATE local_users u SET roles=CASE WHEN $2 THEN array_append(u.roles,'admin')
			ELSE array_remove(u.roles,'admin') END
		FROM access_principals p WHERE p.id=$1 AND p.provider='local' AND p.subject=u.id
			AND ('admin'=ANY(u.roles))<>$2 AND (NOT $2 OR NOT p.suspended)`,
			edit.PrincipalID, edit.Action == "promote")
	}
	for _, id := range c.Revoke {
		b.Queue("UPDATE access_grants SET revoked_at=$2,version=$3 WHERE id=$1 AND revoked_at IS NULL", id, now, r.Revision+1)
	}
	for _, g := range c.Add {
		b.Queue(`INSERT INTO access_grants(id,principal_id,group_id,entry_id,starts_at,expires_at,version,actor,reason)
            VALUES ($1,NULLIF($2,'')::uuid,NULLIF($3,'')::uuid,$4,$5,$6,$7,$8,$9)`,
			g.ID, g.PrincipalID, g.GroupID, g.EntryID, g.StartsAt, g.ExpiresAt, g.Version, r.Actor, c.Reason)
	}
	results := tx.SendBatch(ctx, b)
	defer results.Close()
	for range b.Len() {
		tag, err := results.Exec()
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrAccessStale
		}
	}
	return results.Close()
}
