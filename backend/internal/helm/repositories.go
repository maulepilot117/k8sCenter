package helm

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	kcstore "github.com/kubecenter/kubecenter/internal/store"
)

// RepoKind is the transport of an admin chart repository.
type RepoKind string

const (
	RepoHTTP RepoKind = "http"
	RepoOCI  RepoKind = "oci"
)

var (
	ErrRepoNotFound  = errors.New("helm repository not found")
	ErrRepoNameTaken = errors.New("helm repository name already in use")
)

// Repository is an admin chart repository. The password is never exposed.
type Repository struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Kind        RepoKind  `json:"kind"`
	URL         string    `json:"url"`
	Username    string    `json:"username"`
	HasPassword bool      `json:"hasPassword"`
	CreatedBy   string    `json:"createdBy"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// RepoCredentials are a repository's decrypted credentials.
type RepoCredentials struct{ Username, Password string }

// RepoStore persists admin repositories; the password is encrypted at rest, the username is not.
type RepoStore struct {
	pool *pgxpool.Pool
	key  string
}

func NewRepoStore(pool *pgxpool.Pool, encryptionKey string) *RepoStore {
	return &RepoStore{pool: pool, key: encryptionKey}
}

const repoCols = `id, name, kind, url, username, password_enc IS NOT NULL, created_by, created_at, updated_at`

func scanRepo(row pgx.Row) (*Repository, error) {
	var r Repository
	var kind string
	if err := row.Scan(&r.ID, &r.Name, &kind, &r.URL, &r.Username, &r.HasPassword, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	r.Kind = RepoKind(kind)
	return &r, nil
}

func (s *RepoStore) List(ctx context.Context) ([]Repository, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+repoCols+` FROM helm_repositories ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list helm repositories: %w", err)
	}
	defer rows.Close()
	out := []Repository{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("scan helm repository: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// Get returns a repository and its decrypted credentials.
func (s *RepoStore) Get(ctx context.Context, id int64) (*Repository, *RepoCredentials, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+repoCols+`, password_enc FROM helm_repositories WHERE id=$1`, id)
	var r Repository
	var kind string
	var enc []byte
	if err := row.Scan(&r.ID, &r.Name, &kind, &r.URL, &r.Username, &r.HasPassword, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt, &enc); errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrRepoNotFound
	} else if err != nil {
		return nil, nil, fmt.Errorf("read helm repository: %w", err)
	}
	r.Kind = RepoKind(kind)
	creds := &RepoCredentials{Username: r.Username}
	if len(enc) > 0 {
		pw, err := kcstore.Decrypt(enc, s.key)
		if err != nil {
			return nil, nil, fmt.Errorf("decrypt helm repository password: %w", err)
		}
		creds.Password = string(pw)
	}
	return &r, creds, nil
}

func (s *RepoStore) encrypt(password string) ([]byte, error) {
	if password == "" {
		return nil, nil
	}
	enc, err := kcstore.Encrypt([]byte(password), s.key)
	if err != nil {
		return nil, fmt.Errorf("encrypt helm repository password: %w", err)
	}
	return enc, nil
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func (s *RepoStore) Create(ctx context.Context, r Repository, password string, by string) (int64, error) {
	enc, err := s.encrypt(password)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.pool.QueryRow(ctx, `
		INSERT INTO helm_repositories (name, kind, url, username, password_enc, created_by)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		r.Name, string(r.Kind), r.URL, r.Username, enc, by).Scan(&id)
	if isUnique(err) {
		return 0, ErrRepoNameTaken
	} else if err != nil {
		return 0, fmt.Errorf("create helm repository: %w", err)
	}
	return id, nil
}

// Update replaces name, kind, url and username; a nil password keeps the
// stored one and "" clears it.
func (s *RepoStore) Update(ctx context.Context, id int64, r Repository, password *string) error {
	var tag pgconn.CommandTag
	var err error
	if password == nil {
		tag, err = s.pool.Exec(ctx, `UPDATE helm_repositories SET name=$2, kind=$3, url=$4, username=$5, updated_at=now() WHERE id=$1`,
			id, r.Name, string(r.Kind), r.URL, r.Username)
	} else {
		var enc []byte
		if enc, err = s.encrypt(*password); err != nil {
			return err
		}
		tag, err = s.pool.Exec(ctx, `UPDATE helm_repositories SET name=$2, kind=$3, url=$4, username=$5, password_enc=$6, updated_at=now() WHERE id=$1`,
			id, r.Name, string(r.Kind), r.URL, r.Username, enc)
	}
	if isUnique(err) {
		return ErrRepoNameTaken
	} else if err != nil {
		return fmt.Errorf("update helm repository: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRepoNotFound
	}
	return nil
}

// Delete removes a repository and, in the same transaction, the links that
// point at it; it returns those releases so they are matched again.
func (s *RepoStore) Delete(ctx context.Context, id int64) ([]ReleaseKey, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin helm repository delete: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	rows, err := tx.Query(ctx, `DELETE FROM helm_source_links WHERE kind='repository' AND ref=$1 RETURNING cluster_id, namespace, release`,
		strconv.FormatInt(id, 10))
	if err != nil {
		return nil, fmt.Errorf("delete helm repository links: %w", err)
	}
	var keys []ReleaseKey
	for rows.Next() {
		var k ReleaseKey
		if err := rows.Scan(&k.ClusterID, &k.Namespace, &k.Release); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan helm repository link: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("delete helm repository links: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM helm_repositories WHERE id=$1`, id)
	if err != nil {
		return nil, fmt.Errorf("delete helm repository: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrRepoNotFound
	}
	return keys, tx.Commit(ctx)
}
