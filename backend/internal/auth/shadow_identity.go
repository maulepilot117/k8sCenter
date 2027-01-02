package auth

import (
	"encoding/base64"
	"slices"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/kubecenter/kubecenter/internal/access"
)

// providerIdentity is private to the provider that verified the claims. A JWT,
// an editable user alias, or a display group cannot supply shadow evidence.
type providerIdentity struct {
	instance, subject string
	groups            []string
}

func encodePart(value string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(value))
}

func oidcIdentity(id, issuer, subject string, groups []string) *providerIdentity {
	if id == "" || issuer == "" || subject == "" {
		return nil
	}
	return &providerIdentity{
		instance: encodePart(id) + "." + encodePart(issuer), subject: subject,
		groups: slices.Clone(groups),
	}
}

// Retain the exact group DNs from the same directory response used for
// login. Display CNs are ambiguous across organizational units. Incomplete
// responses must not replace previous evidence or change legacy sign-in.
func (p *LDAPProvider) mapLoginUser(search func(*ldap.SearchRequest) (*ldap.SearchResult, error), entry *ldap.Entry, complete bool) *User {
	var keys []string
	for _, a := range entry.Attributes {
		switch {
		case strings.HasPrefix(strings.ToLower(a.Name), "memberof;"):
			complete = false
		case strings.EqualFold(a.Name, "memberOf"):
			keys = append(keys, a.Values...)
		}
	}
	groups, _ := p.checkedGroups(func(req *ldap.SearchRequest) (*ldap.SearchResult, error) {
		res, err := search(req)
		if err != nil || len(res.Referrals) > 0 {
			complete = false
		} else if len(keys) == 0 {
			for _, group := range res.Entries {
				keys = append(keys, group.DN)
			}
		}
		return res, err
	}, entry, entry.DN, false)
	u := p.mapToUser(entry, groups)
	if !complete {
		return u
	}
	for _, key := range keys {
		if dn, err := ldap.ParseDN(key); err != nil || len(dn.RDNs) == 0 {
			return u
		}
	}
	u.shadow = ldapIdentity(p.config, entry, keys)
	return u
}

func ldapIdentity(cfg LDAPProviderConfig, entry *ldap.Entry, groups []string) *providerIdentity {
	if cfg.ID == "" || cfg.ImmutableIDAttr == "" {
		return nil
	}
	// AD's objectGUID is binary. Preserve bytes and never fall back to DN.
	var attrs [][]byte
	for _, a := range entry.Attributes {
		if strings.EqualFold(a.Name, cfg.ImmutableIDAttr) {
			attrs = append(attrs, a.ByteValues...)
		}
	}
	if len(attrs) != 1 || len(attrs[0]) == 0 {
		return nil
	}
	return &providerIdentity{
		instance: encodePart(cfg.ID) + "." + encodePart(strings.ToLower(cfg.ImmutableIDAttr)),
		subject:  base64.RawURLEncoding.EncodeToString(attrs[0]),
		groups:   slices.Clone(groups),
	}
}

// ShadowIdentity returns evidence for inventory only. Refreshing a session
// must not call this method with its cached user.
func (u *User) ShadowIdentity(at time.Time) (access.Identity, bool) {
	if u == nil || u.ID == "" || at.IsZero() {
		return access.Identity{}, false
	}
	id := access.Identity{Provider: u.Provider, DisplayName: u.Username, KubernetesUsername: u.KubernetesUsername, ObservedAt: at.UTC()}
	switch u.Provider {
	case "local":
		id.Instance, id.Subject = "local", u.ID
	case "ldap", "oidc":
		if u.shadow == nil {
			return access.Identity{}, false
		}
		id.Instance, id.Subject = u.shadow.instance, u.shadow.subject
		id.Groups = slices.Clone(u.shadow.groups)
		id.ExpiresAt = id.ObservedAt.Add(15 * time.Minute)
	default:
		return access.Identity{}, false
	}
	return id, true
}
