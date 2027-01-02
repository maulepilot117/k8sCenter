package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"golang.org/x/crypto/argon2"
)

// maxConcurrentHashes limits parallel Argon2id operations to prevent OOM.
// Each hash uses ~64 MB of memory.
const maxConcurrentHashes = 3

// Argon2id parameters following OWASP recommendations.
const (
	argon2Time    = 1
	argon2Memory  = 64 * 1024 // 64 MB
	argon2Threads = 4
	argon2KeyLen  = 32
	argon2SaltLen = 16
)

// UserStore is the interface for persistent user storage.
// Implemented by store.UserStore (PostgreSQL).
type UserStore interface {
	Create(ctx context.Context, u UserRecord) error
	CreateFirstUser(ctx context.Context, u UserRecord) (bool, error)
	GetByUsername(ctx context.Context, username string) (*UserRecord, error)
	GetByID(ctx context.Context, id string) (*UserRecord, error)
	Count(ctx context.Context) (int, error)
	List(ctx context.Context) ([]UserRecord, error)
	Delete(ctx context.Context, id string) error
	// DeleteLeavingAnAdmin is Delete for an admin removing an account. It
	// refuses with ErrLastAdmin when the account is an admin and deleting it
	// would leave no other local admin, or would leave none able to sign in
	// (holding a password or a passkey) when this one can. The decision
	// takes the same lock as revoking passkeys (KTD17, KTD20), so a delete
	// and a revoke cannot each leave the other's admin as the last one.
	DeleteLeavingAnAdmin(ctx context.Context, id string) error
	// UpdatePassword sets the account's password. It refuses with
	// ErrHasPasskeys when the account has passkeys: an account never holds
	// both (passkey plan R16, KTD4).
	UpdatePassword(ctx context.Context, id, passwordPHC string) error
	// ResetPasswordRemovingPasskeys sets the password and deletes the
	// account's passkeys in the same transaction, ending its sessions when
	// any were removed. It is for installs where passkeys are unavailable
	// (R15), so an account can always be recovered. It returns how many
	// passkeys it removed.
	ResetPasswordRemovingPasskeys(ctx context.Context, id, passwordPHC string) (int, error)
}

// ErrHasPasskeys refuses a password for an account that signs in with
// passkeys; recover it with an enrollment link instead.
var ErrHasPasskeys = errors.New("this account signs in with a passkey; issue an enrollment link instead of setting a password")

// UserRecord is the database representation of a local user.
// PasswordPHC stores the password in PHC format: $argon2id$v=19$m=65536,t=1,p=4$<salt>$<hash>.
// It is nil for an account with no password: a passkey-only account or one
// awaiting enrollment (passkey plan KTD4). Such an account cannot sign in
// with a password.
type UserRecord struct {
	ID          string   `json:"id"`
	Username    string   `json:"username"`
	PasswordPHC *string  `json:"-"`
	K8sUsername string   `json:"k8sUsername"`
	K8sGroups   []string `json:"k8sGroups"`
	Roles       []string `json:"roles"`
	// SessionEpoch is the account's session epoch (passkey plan KTD6),
	// read by GetByUsername in the same row read as PasswordPHC so a
	// password sign-in starts at the epoch its hash was checked against.
	// Other reads leave it 0.
	SessionEpoch int64 `json:"-"`
}

func (r *UserRecord) toUser() *User {
	return &User{
		ID:                 r.ID,
		Username:           r.Username,
		Provider:           "local",
		KubernetesUsername: r.K8sUsername,
		KubernetesGroups:   r.K8sGroups,
		Roles:              r.Roles,
	}
}

// LocalProvider authenticates users against a PostgreSQL-backed local account store.
type LocalProvider struct {
	store   UserStore
	logger  *slog.Logger
	hashSem chan struct{} // limits concurrent Argon2id operations
}

// NewLocalProvider creates a LocalProvider backed by the given UserStore.
func NewLocalProvider(store UserStore, logger *slog.Logger) *LocalProvider {
	return &LocalProvider{
		store:   store,
		logger:  logger,
		hashSem: make(chan struct{}, maxConcurrentHashes),
	}
}

func (p *LocalProvider) Type() string { return "local" }

// Store returns the underlying UserStore for direct List/Delete access.
func (p *LocalProvider) Store() UserStore { return p.store }

// UpdatePassword validates, hashes, and stores a new password for the given
// user, refusing with ErrHasPasskeys when the account has passkeys. Password
// validation (8-128 chars) is enforced here as the single source of truth.
func (p *LocalProvider) UpdatePassword(ctx context.Context, id, newPassword string) error {
	phc, err := p.hashNewPassword(ctx, newPassword)
	if err != nil {
		return err
	}
	return p.store.UpdatePassword(ctx, id, phc)
}

// ResetPasswordRemovingPasskeys is UpdatePassword for an install where
// passkeys are unavailable: the account's passkeys are deleted with the
// password change, and the count removed is returned for the audit log.
func (p *LocalProvider) ResetPasswordRemovingPasskeys(ctx context.Context, id, newPassword string) (int, error) {
	phc, err := p.hashNewPassword(ctx, newPassword)
	if err != nil {
		return 0, err
	}
	return p.store.ResetPasswordRemovingPasskeys(ctx, id, phc)
}

// hashNewPassword validates a new password and returns its PHC string.
func (p *LocalProvider) hashNewPassword(ctx context.Context, newPassword string) (string, error) {
	if len(newPassword) < 8 || len(newPassword) > 128 {
		return "", ErrPasswordInvalid
	}

	// Acquire hash semaphore with context cancellation support.
	select {
	case p.hashSem <- struct{}{}:
		defer func() { <-p.hashSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating salt: %w", err)
	}
	hash := argon2.IDKey([]byte(newPassword), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return encodePHC(salt, hash), nil
}

// Authenticate validates credentials against the database.
func (p *LocalProvider) Authenticate(ctx context.Context, creds Credentials) (*User, error) {
	stored, err := p.store.GetByUsername(ctx, creds.Username)

	// Acquire hash semaphore to limit concurrent Argon2id operations (each uses ~64 MB).
	select {
	case p.hashSem <- struct{}{}:
		defer func() { <-p.hashSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	// An unknown user, an account with no password and an unreadable hash
	// (such as the rollback sentinel 000034 writes) all fail the same way and
	// in the same time as a wrong password, so neither the error nor the
	// timing reveals which accounts exist or are passkey-only (R5).
	if err != nil || stored.PasswordPHC == nil {
		burnDummyHash(creds.Password)
		return nil, ErrInvalidCredentials
	}
	salt, storedHash, err := parsePHC(*stored.PasswordPHC)
	if err != nil {
		burnDummyHash(creds.Password)
		return nil, ErrInvalidCredentials
	}

	hash := argon2.IDKey([]byte(creds.Password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	if subtle.ConstantTimeCompare(hash, storedHash) != 1 {
		return nil, ErrInvalidCredentials
	}

	// The new session starts at the epoch read with the hash, not one read
	// when the tokens are minted: a sign-in-method change that commits in
	// between then ends this session like every other (KTD6).
	user := stored.toUser()
	user.SessionEpoch = stored.SessionEpoch
	return user, nil
}

// CreateFirstUser atomically creates the first user only if no users exist.
// Atomicity is enforced at the database level (no Go mutex needed).
func (p *LocalProvider) CreateFirstUser(ctx context.Context, username, password string, roles []string) (*User, error) {
	record, err := p.hashAndBuild(ctx, username, password, roles)
	if err != nil {
		return nil, err
	}
	return p.createFirst(ctx, record)
}

// CreateFirstUserWithoutPassword is CreateFirstUser for a first admin who
// signs in with the passkey setup registers (passkey plan R13, KTD19).
func (p *LocalProvider) CreateFirstUserWithoutPassword(ctx context.Context, username string, roles []string) (*User, error) {
	record, err := newUserRecord(username, roles)
	if err != nil {
		return nil, err
	}
	return p.createFirst(ctx, record)
}

// createFirst stores record only if no users exist yet.
func (p *LocalProvider) createFirst(ctx context.Context, record *UserRecord) (*User, error) {
	created, err := p.store.CreateFirstUser(ctx, *record)
	if err != nil {
		return nil, fmt.Errorf("creating first user: %w", err)
	}
	if !created {
		return nil, ErrSetupCompleted
	}

	p.logger.Info("first local user created", "username", record.Username, "roles", record.Roles, "password", record.PasswordPHC != nil)
	return record.toUser(), nil
}

// CreateUserOpts holds optional parameters for CreateUser.
type CreateUserOpts struct {
	K8sUsername string
	K8sGroups   []string
}

// CreateUser adds a new local user with Argon2id-hashed password.
// If opts is provided, k8sUsername and k8sGroups override defaults.
func (p *LocalProvider) CreateUser(ctx context.Context, username, password string, roles []string, opts *CreateUserOpts) (*User, error) {
	record, err := p.hashAndBuild(ctx, username, password, roles)
	if err != nil {
		return nil, err
	}
	return p.create(ctx, record, opts)
}

// CreateUserWithoutPassword adds a new local user who has no password: they
// cannot sign in until they register a passkey with an enrollment link
// (passkey plan R10). opts overrides the Kubernetes identity as for
// CreateUser.
func (p *LocalProvider) CreateUserWithoutPassword(ctx context.Context, username string, roles []string, opts *CreateUserOpts) (*User, error) {
	record, err := newUserRecord(username, roles)
	if err != nil {
		return nil, err
	}
	return p.create(ctx, record, opts)
}

// create stores a new user built by CreateUser or CreateUserWithoutPassword.
func (p *LocalProvider) create(ctx context.Context, record *UserRecord, opts *CreateUserOpts) (*User, error) {
	// Apply optional k8s identity overrides
	if opts != nil {
		if opts.K8sUsername != "" {
			record.K8sUsername = opts.K8sUsername
		}
		if len(opts.K8sGroups) > 0 {
			record.K8sGroups = opts.K8sGroups
		}
	}

	if err := p.store.Create(ctx, *record); err != nil {
		if errors.Is(err, ErrDuplicateUser) {
			return nil, ErrDuplicateUser
		}
		return nil, fmt.Errorf("creating user: %w", err)
	}

	p.logger.Info("local user created", "username", record.Username, "roles", record.Roles,
		"k8sUsername", record.K8sUsername, "k8sGroups", record.K8sGroups, "password", record.PasswordPHC != nil)
	return record.toUser(), nil
}

// UserCount returns the number of local users.
func (p *LocalProvider) UserCount() int {
	count, err := p.store.Count(context.Background())
	if err != nil {
		p.logger.Error("failed to count users", "error", err)
		return 0
	}
	return count
}

// GetUserByID looks up a user by their ID.
func (p *LocalProvider) GetUserByID(id string) (*User, error) {
	record, err := p.store.GetByID(context.Background(), id)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, id)
	}
	return record.toUser(), nil
}

// GetUserByIDContext preserves the store's distinction between a missing
// account and a failed lookup so a managed refresh can be retried safely.
func (p *LocalProvider) GetUserByIDContext(ctx context.Context, id string) (*User, error) {
	record, err := p.store.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return record.toUser(), nil
}

// hashAndBuild hashes the password and builds a UserRecord.
func (p *LocalProvider) hashAndBuild(ctx context.Context, username, password string, roles []string) (*UserRecord, error) {
	// Acquire hash semaphore with context cancellation support.
	select {
	case p.hashSem <- struct{}{}:
		defer func() { <-p.hashSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generating salt: %w", err)
	}

	hash := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)

	record, err := newUserRecord(username, roles)
	if err != nil {
		return nil, err
	}
	phc := encodePHC(salt, hash)
	record.PasswordPHC = &phc
	return record, nil
}

// newUserRecord builds a UserRecord with a new ID and no password.
func newUserRecord(username string, roles []string) (*UserRecord, error) {
	id, err := generateID()
	if err != nil {
		return nil, fmt.Errorf("generating user ID: %w", err)
	}
	return &UserRecord{
		ID:          id,
		Username:    username,
		K8sUsername: username,
		K8sGroups:   []string{"k8scenter:users"},
		Roles:       roles,
	}, nil
}

// burnDummyHash spends the same Argon2id work as a real password check, for a
// sign-in that cannot reach one. The caller holds hashSem.
func burnDummyHash(password string) {
	argon2.IDKey([]byte(password), make([]byte, argon2SaltLen), argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
}

// encodePHC encodes salt and hash into PHC format: $argon2id$v=19$m=65536,t=1,p=4$<salt>$<hash>
func encodePHC(salt, hash []byte) string {
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argon2Memory, argon2Time, argon2Threads, b64Salt, b64Hash)
}

// parsePHC extracts salt and hash from a PHC-format string.
func parsePHC(phc string) (salt, hash []byte, err error) {
	var version int
	var memory, time, threads uint32
	var b64Salt, b64Hash string

	_, err = fmt.Sscanf(phc, "$argon2id$v=%d$m=%d,t=%d,p=%d$%s",
		&version, &memory, &time, &threads, &b64Salt)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid PHC format: %w", err)
	}

	// Split the last segment — Sscanf captures everything after the 4th $
	// The format is <salt>$<hash>, so split on $
	parts := splitLast(b64Salt, '$')
	if len(parts) != 2 {
		return nil, nil, fmt.Errorf("invalid PHC format: missing hash segment")
	}
	b64Salt = parts[0]
	b64Hash = parts[1]

	salt, err = base64.RawStdEncoding.DecodeString(b64Salt)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding salt: %w", err)
	}
	hash, err = base64.RawStdEncoding.DecodeString(b64Hash)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding hash: %w", err)
	}
	return salt, hash, nil
}

// splitLast splits s into two parts at the last occurrence of sep.
func splitLast(s string, sep byte) []string {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == sep {
			return []string{s[:i], s[i+1:]}
		}
	}
	return []string{s}
}

func generateID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
