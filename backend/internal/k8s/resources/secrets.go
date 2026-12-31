package resources

import (
	"encoding/base64"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const kindSecret = "secrets"

// lastAppliedConfigAnnotation is the annotation kubectl uses to store the full
// original manifest, which may contain plaintext secret values (stringData).
const lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// maskedSecret returns a copy of a Secret with all data values replaced by "****"
// and the kubectl.kubernetes.io/last-applied-configuration annotation stripped
// to prevent leaking plaintext secret values.
func maskedSecret(s *corev1.Secret) *corev1.Secret {
	// Deep-copy metadata and other pointer fields without duplicating
	// secret values. Construct independent maps from keys alone.
	header := *s
	header.Data, header.StringData = nil, nil
	cp := header.DeepCopy()
	if s.Data != nil {
		cp.Data = make(map[string][]byte, len(s.Data))
		for k := range s.Data {
			cp.Data[k] = []byte("****")
		}
	}
	if s.StringData != nil {
		cp.StringData = make(map[string]string, len(s.StringData))
		for k := range s.StringData {
			cp.StringData[k] = "****"
		}
	}
	// Strip last-applied-configuration annotation which may contain plaintext
	// secret values (stringData) from the original kubectl apply manifest.
	if cp.Annotations != nil {
		delete(cp.Annotations, lastAppliedConfigAnnotation)
	}
	return cp
}

// HandleListSecrets handles GET /api/v1/resources/secrets[/:namespace]
// Secrets are NOT cached in the informer — they are fetched on-demand via
// the impersonated client. All data values are masked in list responses.
func (h *Handler) HandleListSecrets(w http.ResponseWriter, r *http.Request) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	params := parseListParams(r)

	if params.Namespace != "" {
		if !h.checkAccess(w, r, user, "list", kindSecret, params.Namespace) {
			return
		}
	} else {
		if !h.checkAccess(w, r, user, "list", kindSecret, "") {
			return
		}
	}

	cs, err := h.impersonatingClient(r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create client", err.Error())
		return
	}

	opts := metav1.ListOptions{}
	if params.LabelSelector != "" {
		opts.LabelSelector = params.LabelSelector
	}
	if params.Limit > 0 {
		opts.Limit = int64(params.Limit)
	}
	if params.Continue != "" {
		opts.Continue = params.Continue
	}

	list, err := cs.CoreV1().Secrets(params.Namespace).List(r.Context(), opts)
	if err != nil {
		mapK8sError(w, err, "list", "Secret", params.Namespace, "")
		return
	}

	masked := make([]corev1.Secret, len(list.Items))
	for i := range list.Items {
		masked[i] = *maskedSecret(&list.Items[i])
	}

	writeList(w, masked, len(masked), list.Continue)
}

// HandleGetSecret handles GET /api/v1/resources/secrets/:namespace/:name
// Data values are masked.
func (h *Handler) HandleGetSecret(w http.ResponseWriter, r *http.Request) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	ns := chi.URLParam(r, "namespace")
	name := chi.URLParam(r, "name")
	if !h.checkAccess(w, r, user, "get", kindSecret, ns) {
		return
	}

	cs, err := h.impersonatingClient(r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create client", err.Error())
		return
	}
	obj, err := cs.CoreV1().Secrets(ns).Get(r.Context(), name, metav1.GetOptions{})
	if err != nil {
		mapK8sError(w, err, "get", "Secret", ns, name)
		return
	}
	writeData(w, maskedSecret(obj))
}

// HandleRevealSecret handles GET /api/v1/resources/secrets/:namespace/:name/reveal/:key
// Returns the plaintext value of a single secret key. Audit-logged.
func (h *Handler) HandleRevealSecret(w http.ResponseWriter, r *http.Request) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	ns := chi.URLParam(r, "namespace")
	name := chi.URLParam(r, "name")
	key := chi.URLParam(r, "key")
	if !h.checkAccess(w, r, user, "get", kindSecret, ns) {
		return
	}

	cs, err := h.impersonatingClient(r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create client", err.Error())
		return
	}
	obj, err := cs.CoreV1().Secrets(ns).Get(r.Context(), name, metav1.GetOptions{})
	if err != nil {
		mapK8sError(w, err, "get", "Secret", ns, name)
		return
	}

	val, exists := obj.Data[key]
	if !exists {
		writeError(w, http.StatusNotFound, "key '"+key+"' not found in secret '"+name+"'", "")
		return
	}

	h.auditWrite(r, user, audit.ActionReveal, "Secret", ns, name, audit.ResultSuccess)

	writeData(w, map[string]string{
		"key":   key,
		"value": base64.StdEncoding.EncodeToString(val),
	})
}
