package main

import (
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net/url"
	"os"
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
	i.Prepare = func(r ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		dep, ok := pins[investigationPin{r.ID, r.Revision, r.Model}]
		if ok {
			if dep.Route.Kind != r.Kind || dep.Route.Origin != r.Origin || dep.Route.FixedPath != r.FixedPath || dep.Route.TrustRef != r.TrustRef {
				return nil, contract.ErrInvalidConnection
			}
		} else {
			// Only the direct API-key clouds accept an empty identity.
			dep.Binder = router
		}
		// Always carry the live resolved route, including its private connection.
		dep.Route, dep.Decision, dep.Maximum, dep.Model, dep.Timeout = r, d, max, m, 2*time.Minute
		return provider.PrepareTransfer(dep, q, "investigation")
	}
	return nil
}
