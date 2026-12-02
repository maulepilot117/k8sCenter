package server

// handle_passkey_me.go — the caller's own passkeys (passkey plan U10, R8,
// R34). Enrollment, rename and removal follow in U18.

import (
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// passkeySummary is one passkey as its owner sees it. The credential id,
// public key and counters never leave the server.
type passkeySummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Provider names the password manager or security key, from the
	// passkey's AAGUID; "Unknown provider" when it reports none.
	Provider string `json:"provider"`
	// Synced reports a passkey that can be synced across devices (backup
	// eligible). False means it is bound to one device. It is what the
	// authenticator reports, not an attested fact (R34).
	Synced    bool      `json:"synced"`
	CreatedAt time.Time `json:"createdAt"`
	// LastUsedAt is null for a passkey never used to sign in or step up.
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

// handleListMyPasskeys lists the caller's passkeys, oldest first. An account
// that is not local, or an install without passkeys, has none.
func (s *Server) handleListMyPasskeys(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	out := []passkeySummary{}
	if user.Provider == "local" && s.Passkeys != nil {
		creds, err := s.Passkeys.Passkeys(r.Context(), user.ID)
		if err != nil {
			s.Logger.Error("listing passkeys", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read your passkeys; try again"},
			})
			return
		}
		for _, c := range creds {
			out = append(out, passkeySummary{
				ID:         c.ID,
				Name:       c.Name,
				Provider:   s.ProviderNames.Name(c.AAGUID),
				Synced:     c.BackupEligible,
				CreatedAt:  c.CreatedAt,
				LastUsedAt: c.LastUsedAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, api.Response{Data: out, Metadata: &api.Metadata{Total: len(out)}})
}
