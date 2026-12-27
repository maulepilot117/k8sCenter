package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
)

type investigationPin struct {
	RouteID  string `json:"routeId"`
	Revision int64  `json:"revision"`
	Model    string `json:"model"`
}

type investigationBinding struct {
	investigationPin
	Kind             string `json:"kind"`
	Endpoint         string `json:"endpoint"`
	CredentialSHA256 string `json:"credentialSHA256"`
	Auth             string `json:"auth"`
	Tenant           string `json:"tenant"`
	Upstream         string `json:"upstream"`
	ResponseModel    string `json:"responseModel"`
	ResponseProvider string `json:"responseProvider"`
	LocalOnly        bool   `json:"localOnly"`
	Principal        string `json:"principal"`
	Region           string `json:"region"`
	Project          string `json:"project"`
}

// Load only at startup. The file pins installation approvals, never keys,
// transport settings, model capabilities or per-request budget decisions.
func loadInvestigationBindings(router *ai.Router, path string) (map[investigationPin]provider.Dependencies, error) {
	if path == "" {
		return nil, nil
	}
	invalid := contract.ErrInvalidConnection
	f, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	var file struct {
		Routes []investigationBinding `json:"routes"`
	}
	if err != nil || len(data) > limit || json.Unmarshal(data, &file, json.RejectUnknownMembers(true)) != nil || len(file.Routes) == 0 || len(file.Routes) > 256 {
		return nil, invalid
	}
	pins := make(map[investigationPin]provider.Dependencies, len(file.Routes))
	for _, b := range file.Routes {
		_, duplicate := pins[b.investigationPin]
		id, err := uuid.Parse(b.RouteID)
		if duplicate || err != nil || id == uuid.Nil || id.String() != b.RouteID {
			return nil, invalid
		}
		c, err := router.Prepare(contract.Connection{Kind: b.Kind, Endpoint: b.Endpoint})
		if err != nil || c.Endpoint != b.Endpoint {
			return nil, invalid
		}
		u, _ := url.Parse(c.Endpoint) // validated and normalized by Router.Prepare
		r := ai.Route{ID: b.RouteID, Revision: b.Revision, Model: b.Model, Kind: b.Kind,
			Origin: u.Scheme + "://" + u.Host, FixedPath: u.Path, TrustRef: c.TrustRef}
		d := provider.Dependencies{Route: r}
		switch b.Kind {
		case "bedrock", "vertex-ai", "azure-openai":
			if b.CredentialSHA256 != "" || b.Auth != "" || b.LocalOnly || b.Upstream != "" || b.ResponseModel != "" || b.ResponseProvider != "" {
				return nil, invalid
			}
			d.Identity = ai.CloudIdentity{RouteID: b.RouteID, Revision: b.Revision, Model: b.Model, Principal: b.Principal, Tenant: b.Tenant, Region: b.Region, Project: b.Project}
			if _, _, err := ai.CloudEndpoints(r, d.Identity); err != nil {
				return nil, invalid
			}
			d.Binder = router
		default:
			pin, err := hex.DecodeString(b.CredentialSHA256)
			if err != nil || len(pin) != 32 || b.Principal != "" || b.Region != "" || b.Project != "" {
				return nil, invalid
			}
			d.Gateway = ai.GatewayPolicy{RouteID: b.RouteID, Revision: b.Revision, Kind: b.Kind, Endpoint: b.Endpoint, Model: b.Model,
				Tenant: b.Tenant, Upstream: b.Upstream, Auth: b.Auth, ResponseModel: b.ResponseModel, ResponseProvider: b.ResponseProvider,
				CredentialSHA256: [32]byte(pin), LocalOnly: b.LocalOnly, Manual: true}
			if _, err := ai.GatewayEndpoint(r, d.Gateway, false); err != nil {
				return nil, invalid
			}
			d.GatewayBinder = &ai.ApprovedGateway{Router: router, Policy: d.Gateway}
		}
		pins[b.investigationPin] = d
	}
	return pins, nil
}

func configureInvestigationProviders(i *ai.Investigations, router *ai.Router, path string) error {
	if i == nil || router == nil {
		return contract.ErrInvalidConnection
	}
	pins, err := loadInvestigationBindings(router, path)
	if err != nil {
		return err
	}
	resolve := func(r ai.Route) (provider.Dependencies, error) {
		dep, ok := pins[investigationPin{r.ID, r.Revision, r.Model}]
		if ok {
			if dep.Route.Kind != r.Kind || dep.Route.Origin != r.Origin || dep.Route.FixedPath != r.FixedPath || dep.Route.TrustRef != r.TrustRef {
				return provider.Dependencies{}, contract.ErrInvalidConnection
			}
		} else {
			// An installed approval for this connection cannot be bypassed
			// by changing its revision or model and using automatic setup.
			for pin := range pins {
				if pin.RouteID == r.ID {
					return provider.Dependencies{}, contract.ErrInvalidConnection
				}
			}
			if local, ok := r.LocalGateway(); ok {
				dep.Gateway = local
				dep.GatewayBinder = &ai.ApprovedGateway{Router: router, Policy: local}
			} else {
				switch r.Kind {
				case "openai", "anthropic", "gemini", "azure-openai":
					dep.Binder = router
				default:
					return provider.Dependencies{}, contract.ErrInvalidConnection
				}
			}
		}
		dep.Route = r
		return dep, nil
	}
	// Legacy setup validates the existing governed scope without I/O.
	i.CheckBinding = func(r ai.Route, s contract.Scope, key []byte) bool {
		dep, err := resolve(r)
		return err == nil && contract.ValidBudgetScope(s, time.Now()) &&
			r.ID == s.RouteID && r.Revision == s.RouteRev && r.Model == s.Model &&
			provider.ValidateBinding(dep) == nil && validInvestigationCredential(dep, key)
	}
	i.CheckProvider = func(ctx context.Context, r ai.Route, key []byte, bind ai.MetadataBinder) (*ai.Model, error) {
		dep, err := resolve(r)
		if err != nil {
			return nil, ai.ErrModelTrust
		}
		if !validInvestigationCredential(dep, key) {
			return nil, ai.ErrModelAuth
		}
		var denied bool
		listed, err := provider.CheckMetadata(ctx, dep, func(ctx context.Context, target string) (ai.CloudBinding, error) {
			if bind == nil {
				denied = true
				return ai.CloudBinding{}, ai.ErrModelTrust
			}
			b, err := bind(ctx, target)
			denied = err != nil
			return b, err
		})
		switch {
		case denied:
			return nil, ai.ErrModelTrust
		case err == nil:
			return listed, nil
		case err == provider.ErrAuthentication:
			return nil, ai.ErrModelAuth
		case err == provider.ErrModelUnavailable:
			return nil, ai.ErrModelID
		default:
			return nil, ai.ErrModelMetadata
		}
	}
	i.Prepare = func(r ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		dep, err := resolve(r)
		if err != nil {
			return nil, err
		}
		// Dispatch and the authorized scope bound the run. The model
		// transport independently bounds connection and stalled reads.
		dep.Decision, dep.Maximum, dep.Model, dep.Timeout = d, max, m, time.Until(d.Scope.ExpiresAt)
		return provider.PrepareTransfer(dep, q, "investigation")
	}
	return nil
}

// Validate local credential format and gateway pins only. Issuer and vendor
// acceptance require a separately authorized connection to those services.
func validInvestigationCredential(dep provider.Dependencies, key []byte) bool {
	if dep.GatewayBinder != nil && (sha256.Sum256(key) != dep.Gateway.CredentialSHA256 || dep.Gateway.Auth == "none" && !bytes.Equal(key, []byte("no-auth"))) {
		return false
	}
	switch dep.Route.Kind {
	case "azure-openai":
		var ok bool
		if dep.Identity.Principal != "" {
			key, ok = bytes.CutPrefix(key, []byte("entra:"))
		} else {
			key, ok = bytes.CutPrefix(key, []byte("api-key:"))
		}
		if !ok {
			return false
		}
	case "bedrock":
		var source struct {
			ID     string `json:"accessKeyId"`
			Secret string `json:"secretAccessKey"`
		}
		return json.Unmarshal(key, &source, json.RejectUnknownMembers(true)) == nil && source.ID != "" && source.Secret != "" && !strings.ContainsAny(source.ID+source.Secret, " \r\n\t")
	case "vertex-ai":
		raw, err := base64.StdEncoding.Strict().AppendDecode(nil, key)
		defer clear(raw)
		return err == nil && provider.ValidVertexPEM(raw)
	}
	for _, ch := range key {
		if ch < 33 || ch > 126 {
			return false
		}
	}
	return len(key) > 0
}
