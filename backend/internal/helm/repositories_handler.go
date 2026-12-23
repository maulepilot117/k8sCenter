package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"oras.land/oras-go/v2/registry"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// repoAdmin is the part of *RepoStore the repository routes use.
type repoAdmin interface {
	List(ctx context.Context) ([]Repository, error)
	Create(ctx context.Context, r Repository, password, by string) (int64, error)
	Update(ctx context.Context, id int64, r Repository, password *string) error
	Delete(ctx context.Context, id int64) ([]ReleaseKey, error)
}

var repoNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

const (
	msgRepoAddress       = "Repository URL must be a public address"
	msgRepoPlainCreds    = "Credentials need an https:// or oci:// repository URL"
	msgUnknownRepo       = "unknown repository"
	msgSourceUnreachable = "Chart source unreachable"
	maxRepoBody          = 16 << 10
	maxRepoURLLen        = 2048
	maxRepoUsernameLen   = 256
	maxRepoPasswordLen   = 4096
)

// validateOCIRef checks raw is oci://host[:port]/path, without a tag or
// digest, with a public host.
// A refused address wraps ErrRepoURLNotAllowed and a failed lookup
// ErrUnreachable; any other error names only what was typed.
func validateOCIRef(ctx context.Context, raw string) error {
	rest, ok := strings.CutPrefix(raw, "oci://")
	u, err := url.Parse(raw)
	shapeErr := errors.New("url must be oci://host[:port]/path without a tag or digest")
	if !ok || err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery ||
		u.String() != raw || strings.Trim(u.Path, "/") == "" {
		return shapeErr
	}
	// The fetch appends :<version>, so a tag or digest here never resolves.
	if ref, err := registry.ParseReference(rest); err != nil || ref.Reference != "" {
		return shapeErr
	}
	return checkAddr(ctx, "https://"+u.Host)
}

// repoBody is a repository as an admin saves it. A missing or null password
// keeps the stored one; "" clears it.
type repoBody struct {
	Name     string   `json:"name"`
	Kind     RepoKind `json:"kind"`
	URL      string   `json:"url"`
	Username string   `json:"username"`
	Password *string  `json:"password"`
}

// checkRepoBody validates b and writes a 400 when it fails. keptPassword reports
// whether a password would stay stored when b carries none.
func (h *Handler) checkRepoBody(ctx context.Context, w http.ResponseWriter, b repoBody, keptPassword func() (bool, error)) bool {
	bad := func(msg string) bool {
		httputil.WriteError(w, http.StatusBadRequest, msg, "")
		return false
	}
	if !repoNamePattern.MatchString(b.Name) {
		return bad(`name must be a lowercase DNS label: a-z, 0-9 and "-", at most 63 characters`)
	}
	if len(b.URL) > maxRepoURLLen {
		return bad("url is too long")
	}
	if len(b.Username) > maxRepoUsernameLen {
		return bad("username is too long")
	}
	if b.Password != nil && len(*b.Password) > maxRepoPasswordLen {
		return bad("password is too long")
	}
	isOCI := strings.HasPrefix(b.URL, "oci://")
	var err error
	switch {
	case b.Kind != RepoHTTP && b.Kind != RepoOCI:
		return bad(`kind must be "http" or "oci"`)
	case isOCI != (b.Kind == RepoOCI):
		return bad("kind must agree with the url: oci:// is oci, http:// and https:// are http")
	case isOCI:
		err = validateOCIRef(ctx, b.URL)
	default:
		err = ValidateRepoURL(ctx, b.URL)
	}
	if errors.Is(err, ErrRepoURLNotAllowed) {
		h.logger.Info("helm repository URL refused", "error", err)
		return bad(msgRepoAddress)
	} else if errors.Is(err, ErrUnreachable) {
		h.logger.Info("helm repository lookup failed", "error", err)
		httputil.WriteError(w, http.StatusBadGateway, msgSourceUnreachable, "")
		return false
	} else if err != nil {
		return bad(err.Error())
	}
	// safeClient refuses credentials over plain http, so they could never be used.
	if strings.HasPrefix(b.URL, "http://") {
		creds := b.Username != "" || (b.Password != nil && *b.Password != "")
		if !creds && b.Password == nil {
			kept, err := keptPassword()
			if err != nil {
				h.writeRepoStoreErr(w, "read", err)
				return false
			}
			creds = kept
		}
		if creds {
			return bad(msgRepoPlainCreds)
		}
	}
	return true
}

func (h *Handler) requireRepoAdmin(w http.ResponseWriter) bool {
	if h.repoAdmin == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm repositories need the database", "")
		return false
	}
	return true
}

func (h *Handler) writeRepoStoreErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, ErrRepoNotFound):
		httputil.WriteError(w, http.StatusNotFound, "Helm repository not found", "")
	case errors.Is(err, ErrRepoNameTaken):
		httputil.WriteErrorWithReason(w, http.StatusConflict, "A repository with this name already exists", "repository_name_taken", nil)
	default:
		h.logger.Warn("helm repository store failed", "op", op, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to "+op+" the Helm repository", "")
	}
}

// auditRepo records action on repository name. Detail never carries the
// username or the password. A logger error is logged.
func (h *Handler) auditRepo(r *http.Request, user *auth.User, action audit.Action, name, detail string, err error) {
	if h.audit == nil {
		return
	}
	result := audit.ResultSuccess
	if err != nil {
		result = audit.ResultFailure
	}
	if lerr := h.audit.Log(r.Context(), audit.Entry{
		Timestamp: time.Now(), User: user.Username, SourceIP: r.RemoteAddr,
		Action: action, ResourceKind: "HelmRepository", ResourceName: name,
		Result: result, Detail: detail,
	}); lerr != nil {
		h.logger.Warn("helm repository audit failed", "action", action, "error", lerr)
	}
}

func decodeRepoBody(w http.ResponseWriter, r *http.Request) (repoBody, bool) {
	var b repoBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRepoBody)).Decode(&b); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return b, false
	}
	return b, true
}

// repoID parses the {id} URL parameter; an unparseable one is a 404.
func repoID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "Helm repository not found", "")
		return 0, false
	}
	return id, true
}

// writeRepo answers status with repository id as stored.
func (h *Handler) writeRepo(ctx context.Context, w http.ResponseWriter, status int, id int64) {
	repo, _, err := h.repos.Get(ctx, id)
	if err != nil {
		h.writeRepoStoreErr(w, "read", err)
		return
	}
	httputil.WriteJSON(w, status, api.Response{Data: repo})
}

// repoOption is what any signed-in user sees of a repository: no credentials.
type repoOption struct {
	ID   int64    `json:"id"`
	Name string   `json:"name"`
	Kind RepoKind `json:"kind"`
	URL  string   `json:"url"`
}

// HandleListRepositories serves GET /helm/repositories for the install and
// link pickers.
func (h *Handler) HandleListRepositories(w http.ResponseWriter, r *http.Request) {
	if !h.requireRepoAdmin(w) {
		return
	}
	if _, ok := httputil.RequireUser(w, r); !ok {
		return
	}
	repos, err := h.repoAdmin.List(r.Context())
	if err != nil {
		h.writeRepoStoreErr(w, "list", err)
		return
	}
	out := make([]repoOption, len(repos))
	for i, p := range repos {
		out[i] = repoOption{ID: p.ID, Name: p.Name, Kind: p.Kind, URL: p.URL}
	}
	httputil.WriteData(w, out)
}

// HandleAdminListRepositories serves GET /settings/helm-repositories.
func (h *Handler) HandleAdminListRepositories(w http.ResponseWriter, r *http.Request) {
	if !h.requireRepoAdmin(w) {
		return
	}
	repos, err := h.repoAdmin.List(r.Context())
	if err != nil {
		h.writeRepoStoreErr(w, "list", err)
		return
	}
	httputil.WriteData(w, repos)
}

// HandleCreateRepository serves POST /settings/helm-repositories. Saving
// does not contact the repository.
func (h *Handler) HandleCreateRepository(w http.ResponseWriter, r *http.Request) {
	if !h.requireRepoAdmin(w) {
		return
	}
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	b, ok := decodeRepoBody(w, r)
	if !ok || !h.checkRepoBody(r.Context(), w, b, func() (bool, error) { return false, nil }) {
		return
	}
	pw := ""
	if b.Password != nil {
		pw = *b.Password
	}
	id, err := h.repoAdmin.Create(r.Context(), Repository{Name: b.Name, Kind: b.Kind, URL: b.URL, Username: b.Username}, pw, user.Username)
	h.auditRepo(r, user, audit.ActionHelmRepositoryAdd, b.Name, string(b.Kind)+" "+b.URL, err)
	if err != nil {
		h.writeRepoStoreErr(w, "save", err)
		return
	}
	h.writeRepo(r.Context(), w, http.StatusCreated, id)
}

// HandleUpdateRepository serves PUT /settings/helm-repositories/{id}.
func (h *Handler) HandleUpdateRepository(w http.ResponseWriter, r *http.Request) {
	if !h.requireRepoAdmin(w) {
		return
	}
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	id, ok := repoID(w, r)
	if !ok {
		return
	}
	b, ok := decodeRepoBody(w, r)
	if !ok {
		return
	}
	old, creds, err := h.repos.Get(r.Context(), id)
	if err != nil {
		h.writeRepoStoreErr(w, "read", err)
		return
	}
	kept := func() (bool, error) { return creds.Password != "", nil }
	if !h.checkRepoBody(r.Context(), w, b, kept) {
		return
	}
	// A kept password would go to the new host on the next check.
	if b.Password == nil && creds.Password != "" && !sameRepoOrigin(old.URL, b.URL) {
		httputil.WriteError(w, http.StatusBadRequest, "Enter the password again when changing the repository's address", "")
		return
	}
	err = h.repoAdmin.Update(r.Context(), id, Repository{Name: b.Name, Kind: b.Kind, URL: b.URL, Username: b.Username}, b.Password)
	h.auditRepo(r, user, audit.ActionHelmRepositoryUpdate, b.Name, string(b.Kind)+" "+b.URL, err)
	if err != nil {
		h.writeRepoStoreErr(w, "save", err)
		return
	}
	h.writeRepo(r.Context(), w, http.StatusOK, id)
}

// sameRepoOrigin reports whether two repository URLs reach the same origin. An
// oci:// reference is its registry's https origin. An unparsable URL never
// matches.
func sameRepoOrigin(a, b string) bool {
	parse := func(s string) (*url.URL, error) {
		if rest, ok := strings.CutPrefix(s, "oci://"); ok {
			s = "https://" + rest
		}
		return url.Parse(s)
	}
	ua, errA := parse(a)
	ub, errB := parse(b)
	return errA == nil && errB == nil && sameOrigin(ua, ub)
}

// HandleDeleteRepository serves DELETE /settings/helm-repositories/{id}. The
// releases linked to it lose their link and are matched again.
func (h *Handler) HandleDeleteRepository(w http.ResponseWriter, r *http.Request) {
	if !h.requireRepoAdmin(w) {
		return
	}
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	id, ok := repoID(w, r)
	if !ok {
		return
	}
	repo, _, err := h.repos.Get(r.Context(), id)
	if err != nil {
		h.writeRepoStoreErr(w, "read", err)
		return
	}
	keys, err := h.repoAdmin.Delete(r.Context(), id)
	h.auditRepo(r, user, audit.ActionHelmRepositoryDelete, repo.Name,
		fmt.Sprintf("%s %s, %d links dropped", repo.Kind, repo.URL, len(keys)), err)
	if err != nil {
		h.writeRepoStoreErr(w, "delete", err)
		return
	}
	if h.checker != nil {
		for _, k := range keys {
			h.checker.TriggerOne(k)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
