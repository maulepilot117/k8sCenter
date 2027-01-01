package resources

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// native-v1 uses API server order and omits the unknown total. No object,
// impersonation credential or identity is held in a pagination cache. Bind
// the opaque continuation to the entire request scope with authenticated
// encryption. Replicas with the same configured secret can resume a walk.
// Ephemeral deployments restart pagination when the server restarts.
const nativePrefix = "n1."

var processPagingCipher = pagingCipher("")

// ConfigureNativePaging derives an independent key once, at server setup.
func (h *Handler) ConfigureNativePaging(secret string) {
	if secret != "" {
		h.pagingCipher = pagingCipher(secret)
	}
}

func pagingCipher(secret string) cipher.AEAD {
	key := make([]byte, 32)
	if secret == "" {
		rand.Read(key)
	} else {
		derived, err := hkdf.Key(sha256.New, []byte(secret), nil, "kubecenter/resources/native-v1/continuation", 32)
		if err != nil {
			panic(err)
		}
		key = derived
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return aead
}

type nativeCursor struct {
	Continue string
	Read     int
	Expires  int64
}

func expiredPage(w http.ResponseWriter) {
	writeError(w, http.StatusGone, "list continuation expired or no longer matches this request", "")
}

func (c nativeCursor) token(aead cipher.AEAD, scope []byte) string {
	if c.Continue == "" {
		return ""
	}
	raw, _ := json.Marshal(c)
	return nativePrefix + base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, raw, scope))
}

func readNativeCursor(aead cipher.AEAD, token string, scope []byte) (nativeCursor, bool) {
	if token == "" {
		return nativeCursor{Expires: time.Now().Add(5 * time.Minute).Unix()}, true
	}
	data, ok := strings.CutPrefix(token, nativePrefix)
	if !ok || len(data) > 16384 {
		return nativeCursor{}, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(data)
	if err != nil {
		return nativeCursor{}, false
	}
	plain, err := aead.Open(nil, nil, raw, scope)
	var c nativeCursor
	if err != nil || json.Unmarshal(plain, &c) != nil || time.Now().Unix() >= c.Expires {
		return nativeCursor{}, false
	}
	return c, true
}

// HandleListResource already checked list access. Every page also runs a
// new impersonated list, so even a cached allow cannot outlive a revocation.
func (h *Handler) listNative(w http.ResponseWriter, r *http.Request, user *auth.User, clusterID string, adapter ResourceAdapter, sel labels.Selector, params ListParams, q url.Values) {
	ctx, cancel := context.WithTimeout(r.Context(), remoteListTimeout)
	defer cancel()
	var filter podPhaseFilter
	if adapter.Kind() == "pods" {
		var err error
		filter, err = parsePodPhaseFilter(q)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid phase", "phase must be one of Pending, Running, Succeeded, Failed or Unknown")
			return
		}
	}
	revision := h.AccessChecker.revision(clusterID)
	scope, _ := json.Marshal([]any{clusterID, revision, user.ID, user.Provider, user.Username, user.SessionID, user.SessionEpoch, user.Scope, user.KubernetesUsername, auth.GroupKey(ctx, user.KubernetesGroups), adapter.Kind(), params.Namespace, params.Limit, sel.String(), filter, q.Get("table")})
	aead := h.pagingCipher
	if aead == nil {
		aead = processPagingCipher
	}
	cursor, ok := readNativeCursor(aead, params.Continue, scope)
	if !ok {
		expiredPage(w)
		return
	}
	cs, err := h.remoteClientFor(ctx, clusterID, user)
	if err != nil {
		h.Logger.Error("remote list: resolve cluster client", "cluster", clusterID, "kind", adapter.Kind(), "error", err)
		writeError(w, http.StatusBadGateway, "failed to reach the selected cluster", "")
		return
	}
	const maxItems = k8s.RemoteListPageSize * k8s.RemoteListMaxPages
	// Allocate only for rows returned by the bounded upstream lists.
	page := []any{}
	truncated := false
	for range k8s.RemoteListMaxPages {
		opts := metav1.ListOptions{Continue: cursor.Continue, Limit: int64(min(params.Limit-len(page), maxItems-cursor.Read)), LabelSelector: sel.String(), FieldSelector: filter.fieldSelector()}
		items, next, err := adapter.ListDirect(ctx, cs, params.Namespace, opts)
		if err != nil {
			h.remoteListError(w, clusterID, adapter, adapter.DisplayName(), params.Namespace, err)
			return
		}
		if len(items) > int(opts.Limit) || next != "" && next == cursor.Continue {
			writeError(w, http.StatusBadGateway, "invalid list page from the selected cluster", "")
			return
		}
		cursor.Read += len(items)
		cursor.Continue = next
		page = append(page, filter.filterPods(items)...)
		if next == "" {
			break
		}
		if cursor.Read >= maxItems {
			cursor.Continue = ""
			truncated = true
			break
		}
		if len(page) == params.Limit || !filter.active() {
			break
		}
	}
	if revision != h.AccessChecker.revision(clusterID) {
		expiredPage(w)
		return
	}
	if adapter.Kind() == "pods" {
		projectPodPage(page, q.Get("table"))
	}
	meta := map[string]any{"ordering": "apiserver"}
	if token := cursor.token(aead, scope); token != "" {
		meta["continue"] = token
	}
	if truncated {
		meta["truncated"] = true
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": page, "metadata": meta})
}
