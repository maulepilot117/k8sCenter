// Package recovery is the recover-admin subcommand (passkey plan U12, R14,
// KTD13). An operator who can exec into the backend pod restores a
// locked-out admin's access without a shell:
//
//	kubectl exec deploy/<release>-backend -- /kubecenter recover-admin --username <name>
//
// When passkeys are available the admin gets a one-hour enrollment link on
// the passkey hostname, and the output says where that hostname came from
// (the deployment or Settings) so a lookalike is caught before the link is
// handed over. Otherwise, or with --one-time-password, their passkeys are
// deleted, their unused enrollment links stop working, and they get a
// one-time password, which stays valid until an admin resets it.
// --one-time-password does not read the hostname at all, so it works when
// the saved one is wrong or unreadable; it also turns the require-passkeys
// policy off, since under it a password signs in only to enroll a passkey,
// and the admin could not correct the hostname. Either way every session
// the account had ends, and the run is audited as system:recovery. The command
// loads the configuration and PostgreSQL only: no Kubernetes client,
// informers or server.
package recovery

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/config"
	appstore "github.com/kubecenter/kubecenter/internal/store"
)

// Command is the subcommand's name, the binary's first argument.
const Command = "recover-admin"

// Actor is the audit log's user for a recovery.
const Actor = "system:recovery"

// ErrNotAdmin refuses an account without the admin role: the command
// restores admin access, not anyone's.
var ErrNotAdmin = errors.New("only an admin account can be recovered")

// Users is what a recovery needs of the user store.
type Users interface {
	GetByUsername(ctx context.Context, username string) (*auth.UserRecord, error)
	// BumpSessionEpoch ends every session the account has.
	BumpSessionEpoch(ctx context.Context, id string) (int64, error)
}

// AuditStore writes an audit row before the command prints anything, so a
// credential is never handed out unrecorded.
type AuditStore interface {
	Insert(ctx context.Context, e audit.Entry) error
}

// Links is what a one-time password needs of the enrollment link store.
type Links interface {
	// SupersedeEnrollmentLinks ends the account's unused links and returns
	// how many it ended.
	SupersedeEnrollmentLinks(ctx context.Context, userID string) (int64, error)
}

// Policy is the require-passkeys policy (passkey plan KTD14).
type Policy interface {
	RequirePasskeys(ctx context.Context) (bool, error)
	Update(ctx context.Context, patch appstore.AppSettings) error
}

// Deps is what Recover acts through; Run builds it from the configuration.
type Deps struct {
	Users Users
	// Local sets the one-time password.
	Local *auth.LocalProvider
	// Passkeys issues the recovery link; nil until a passkey hostname is in
	// force (the deployment preset or the one an admin saved).
	Passkeys *passkey.Service
	// Origin is the hostname's origin the link points at.
	Origin string
	// HostnameSource says where the hostname came from: SourcePreset or
	// SourceSettings.
	HostnameSource string
	// Links ends the account's unused enrollment links when it gets a
	// one-time password.
	Links Links
	// Policy is turned off by --one-time-password.
	Policy    Policy
	Audit     AuditStore
	ClusterID string
}

// Where the passkey hostname a recovery link uses came from.
const (
	SourcePreset   = "set by the deployment (auth.passkeys.rpid)"
	SourceSettings = "saved by an admin under Settings > Authentication"
)

// Options are the operator's choices for one recovery.
type Options struct {
	// OneTimePassword sets a one-time password, removing the account's
	// passkeys, even while passkeys work: for an operator who does not
	// trust the hostname a link would point at.
	OneTimePassword bool
}

// Result is the credential a recovery issued: a link when passkeys are
// available, otherwise a one-time password.
type Result struct {
	Username  string
	Link      string
	ExpiresAt time.Time
	// Origin and HostnameSource say where the link points and why.
	Origin         string
	HostnameSource string
	Password       string
	// PasskeysRemoved counts the passkeys the password replaced.
	PasskeysRemoved int
	// LinksEnded counts the unused enrollment links the password ended.
	LinksEnded int64
	// PolicyTurnedOff is set when --one-time-password turned the
	// require-passkeys policy off.
	PolicyTurnedOff bool
}

// Recover issues a recovery credential for the admin named username and
// ends their sessions. A refused or failed recovery is audited too.
func Recover(ctx context.Context, d Deps, username string, opts Options) (Result, error) {
	res, detail, err := recoverAdmin(ctx, d, username, opts)
	entry := audit.Entry{
		Timestamp:    time.Now().UTC(),
		ClusterID:    d.ClusterID,
		User:         Actor,
		Action:       audit.ActionAdminRecovery,
		ResourceKind: "User",
		ResourceName: username,
		Result:       audit.ResultSuccess,
		Detail:       detail,
	}
	if err != nil {
		entry.Result, entry.Detail = audit.ResultFailure, err.Error()
	}
	if aerr := d.Audit.Insert(ctx, entry); aerr != nil {
		if err != nil {
			return Result{}, fmt.Errorf("%w (and writing the audit row failed: %w)", err, aerr)
		}
		// The credential is never shown, so it cannot be used; running the
		// command again replaces it. The policy stays off, and a second run
		// finds it off, so only this error can say it was turned off.
		if res.PolicyTurnedOff {
			return Result{}, fmt.Errorf("writing the audit row failed, so nothing is shown; the require-passkeys policy was turned off and stays off (turn it back on under Settings > Authentication once the hostname is correct); run the command again: %w", aerr)
		}
		return Result{}, fmt.Errorf("writing the audit row failed, so nothing is shown; run the command again: %w", aerr)
	}
	return res, err
}

// recoverAdmin does the work of Recover and returns the audit detail.
func recoverAdmin(ctx context.Context, d Deps, username string, opts Options) (Result, string, error) {
	rec, err := d.Users.GetByUsername(ctx, username)
	if errors.Is(err, auth.ErrUserNotFound) {
		return Result{}, "", fmt.Errorf("no local account is named %q", username)
	}
	if err != nil {
		return Result{}, "", fmt.Errorf("reading the account: %w", err)
	}
	if !slices.Contains(rec.Roles, "admin") {
		return Result{}, "", ErrNotAdmin
	}

	res := Result{Username: rec.Username}
	var detail string
	// failed names what this run already changed, for the error and the
	// audit row: a later step can fail after the policy went off or the
	// credential was set, and a second run would not see those changes.
	failed := func(format string, err error) (Result, string, error) {
		switch {
		case detail != "":
			err = fmt.Errorf("%w (already done: %s)", err, detail)
		case res.PolicyTurnedOff:
			err = fmt.Errorf("%w (the require-passkeys policy was already turned off)", err)
		}
		return Result{}, "", fmt.Errorf(format, err)
	}
	if d.Passkeys != nil && !opts.OneTimePassword {
		if d.Origin == "" {
			return Result{}, "", errors.New("passkeys have no origin configured for the link to point at")
		}
		token, link, err := d.Passkeys.IssueEnrollmentLink(ctx, rec.ID, auth.LinkPurposeRecovery, Actor)
		if err != nil {
			return Result{}, "", fmt.Errorf("issuing the recovery link: %w", err)
		}
		res.Origin = strings.TrimRight(d.Origin, "/")
		res.HostnameSource = d.HostnameSource
		res.Link = res.Origin + "/enroll#" + token
		res.ExpiresAt = link.ExpiresAt
		detail = fmt.Sprintf("recovery link issued on %s (hostname %s), expires %s",
			res.Origin, d.HostnameSource, link.ExpiresAt.UTC().Format(time.RFC3339))
	} else {
		password, err := oneTimePassword()
		if err != nil {
			return Result{}, "", err
		}
		// Under the require-passkeys policy the password would sign in only
		// to enroll a passkey, which is what the operator chose not to
		// rely on, and that session cannot correct the hostname. Turning
		// the policy off comes first, so a failure to turn it off leaves
		// the account as it was; a later failure leaves the policy off and
		// says so.
		if opts.OneTimePassword {
			on, err := d.Policy.RequirePasskeys(ctx)
			if err != nil {
				return Result{}, "", fmt.Errorf("reading the require-passkeys policy: %w", err)
			}
			if on {
				off := false
				if err := d.Policy.Update(ctx, appstore.AppSettings{RequirePasskeys: &off}); err != nil {
					return Result{}, "", fmt.Errorf("turning the require-passkeys policy off: %w (it may be off already; check Settings > Authentication)", err)
				}
				res.PolicyTurnedOff = true
			}
		}
		// A link printed by an earlier run, on a hostname the operator may
		// not trust, must not outlive the password that replaced it.
		ended, err := d.Links.SupersedeEnrollmentLinks(ctx, rec.ID)
		if err != nil {
			return failed("ending the account's enrollment links: %w", err)
		}
		removed, err := d.Local.ResetPasswordRemovingPasskeys(ctx, rec.ID, password)
		if err != nil {
			return failed("setting the one-time password: %w", err)
		}
		res.Password, res.PasskeysRemoved, res.LinksEnded = password, removed, ended
		detail = fmt.Sprintf("one-time password set; %d passkeys removed", removed)
		if ended > 0 {
			detail += fmt.Sprintf("; %d unused enrollment links ended", ended)
		}
		if opts.OneTimePassword {
			detail += "; asked for with --one-time-password"
		}
		if res.PolicyTurnedOff {
			detail += "; require-passkeys policy turned off"
		}
	}
	// A link does not end the account's sessions on its own, and a password
	// reset only does when it removed passkeys; recovery always does.
	if _, err := d.Users.BumpSessionEpoch(ctx, rec.ID); err != nil {
		return failed("ending the account's sessions: %w", err)
	}
	return res, detail, nil
}

// oneTimePassword is 144 random bits, base64url encoded (24 characters).
func oneTimePassword() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating a password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Write prints res to w with a warning that it is a credential.
func Write(w io.Writer, res Result) {
	fmt.Fprintf(w, "WARNING: what follows is a credential for the admin account %q.\n", res.Username)
	fmt.Fprintln(w, "Anyone who has it can sign in as that admin. Hand it over directly; do not paste it into tickets, chat or logs.")
	fmt.Fprintln(w)
	if res.Link != "" {
		fmt.Fprintf(w, "Recovery link (single use, expires %s):\n", res.ExpiresAt.UTC().Format(time.RFC3339))
		fmt.Fprintln(w, res.Link)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Opening it registers a new passkey for the account. Existing passkeys are kept; every session the account had has ended.")
		fmt.Fprintln(w)
		source := res.HostnameSource
		if source == "" {
			source = "in force"
		}
		fmt.Fprintf(w, "The link is on %s, the passkey hostname %s.\n", res.Origin, source)
		fmt.Fprintf(w, "If that is not the address people use to reach k8sCenter, do not hand the link over: run %s again with --one-time-password.\n", Command)
		return
	}
	fmt.Fprintln(w, "One-time password:")
	fmt.Fprintln(w, res.Password)
	fmt.Fprintln(w)
	fmt.Fprintf(w, "It stays valid until an admin resets it from the Users page. %d passkeys were removed; every session the account had has ended.\n", res.PasskeysRemoved)
	if res.LinksEnded > 0 {
		fmt.Fprintf(w, "%d unused enrollment links for the account no longer work.\n", res.LinksEnded)
	}
	if res.PolicyTurnedOff {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "The require-passkeys policy was on. It is now off, so this password signs in to a full session.")
		fmt.Fprintln(w, "Correct the passkey hostname under Settings > Authentication, then turn the policy back on there.")
	}
}

// Opener builds a recovery's dependencies from the configuration file at
// configPath; with opts.OneTimePassword it reads no passkey hostname. The
// returned func releases them.
type Opener func(ctx context.Context, configPath string, opts Options, logs io.Writer) (Deps, func(), error)

// Run runs the subcommand with args (those after its name) and returns the
// process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return run(ctx, args, stdout, stderr, Open)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, open Opener) int {
	fs := flag.NewFlagSet(Command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	username := fs.String("username", "", "the admin account to recover (required)")
	configPath := fs.String("config", "", "path to config file")
	var opts Options
	fs.BoolVar(&opts.OneTimePassword, "one-time-password", false,
		"set a one-time password (removing the account's passkeys) even while passkeys work; the passkey hostname is not read")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *username == "" || fs.NArg() != 0 {
		fmt.Fprintf(stderr, "usage: %s --username <name> [--one-time-password] [--config <path>]\n", Command)
		return 2
	}
	d, release, err := open(ctx, *configPath, opts, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", Command, err)
		return 1
	}
	defer release()
	res, err := Recover(ctx, d, *username, opts)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", Command, err)
		return 1
	}
	Write(stdout, res)
	return 0
}

// Open loads the configuration and connects to PostgreSQL. Logs go to
// logs, never stdout, which carries only the credential.
func Open(ctx context.Context, configPath string, opts Options, logs io.Writer) (Deps, func(), error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return Deps{}, nil, fmt.Errorf("loading config: %w", err)
	}
	if cfg.Database.URL == "" {
		return Deps{}, nil, errors.New("no database is configured; local accounts live in PostgreSQL")
	}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	db, err := appstore.New(ctx, cfg.Database.URL, 2, 1, logger)
	if err != nil {
		return Deps{}, nil, fmt.Errorf("connecting to the database: %w", err)
	}
	users := appstore.NewUserStore(db.Pool)
	settings := appstore.NewSettingsService(db.Pool, cfg.DataEncryptionKey())
	passkeys := appstore.NewPasskeyStore(db.Pool)
	d := Deps{
		Users:     users,
		Local:     auth.NewLocalProvider(users, logger),
		Links:     passkeys,
		Policy:    settings,
		Audit:     audit.NewPostgresStore(db.Pool),
		ClusterID: cfg.ClusterID,
	}
	// A forced one-time password needs no hostname, so a wrong or
	// unreadable one cannot stand in its way.
	if opts.OneTimePassword {
		return d, db.Close, nil
	}
	// Passkeys are always on: once a hostname is in force the account gets a
	// recovery link, and before that a one-time password. A hostname that
	// cannot be read stops recovery rather than guessing which; the error
	// names --one-time-password as the way past it.
	pk := cfg.Auth.Passkeys
	hosts := passkey.NewHostnames(passkey.Config{RPID: pk.RPID, Origins: pk.Origins, DisplayName: pk.RPDisplayName()}, settings)
	switch rp, err := hosts.Current(ctx); {
	case errors.Is(err, passkey.ErrNotConfigured):
	case err != nil:
		db.Close()
		return Deps{}, nil, fmt.Errorf("reading the passkey hostname: %w (run again with --one-time-password to recover without it)", err)
	default:
		d.Passkeys = passkey.NewWithHostnames(hosts, passkeys, users)
		d.HostnameSource = SourceSettings
		if hosts.Preset() {
			d.HostnameSource = SourcePreset
		}
		if len(rp.Origins) > 0 {
			d.Origin = rp.Origins[0]
		}
	}
	return d, db.Close, nil
}
