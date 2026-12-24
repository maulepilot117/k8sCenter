package ai

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// CloudIdentity is installation-owned configuration for one shared route
// revision. It has no user-controlled authority URL or credential chain.
type CloudIdentity struct {
	RouteID, Model, Principal, Region, Project, Tenant string
	Revision                                           int64
}

type CloudBinding struct {
	Provider, Identity http.RoundTripper
	Credential         []byte
}

var (
	cloudModel  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,191}$`)
	azureOrigin = regexp.MustCompile(`^https://[a-z0-9][a-z0-9-]{0,61}[a-z0-9]\.openai\.azure\.com$`)
	awsRegion   = regexp.MustCompile(`^(us|ca|mx|sa|eu|ap|il|me|af)-(central|north|south|east|west|northeast|southeast|northwest|southwest)-[1-9][0-9]?$`)
	// Accept foundation model IDs. A second provider segment would allow
	// geographic or global inference profiles that route across regions.
	awsModel      = regexp.MustCompile(`^[a-z0-9-]+\.[a-zA-Z0-9-]+(\.[0-9][a-zA-Z0-9-]*)*(:[0-9]+)?$`)
	awsRole       = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,128}$`)
	vertexRegion  = regexp.MustCompile(`^[a-z]{2,18}-[a-z]{2,16}[1-9][0-9]?$`)
	vertexProject = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
)

// CloudEndpoints derives both URLs from a pinned root and typed IDs. No
// arbitrary paths, query parameters, alternate audiences or global fallback.
func CloudEndpoints(r Route, id CloudIdentity) (provider, authority string, err error) {
	invalid := contract.ErrInvalidConnection
	if r.FixedPath != "" || r.TrustRef != "" || r.ID == "" || r.Revision <= 0 || (r.Kind != "bedrock" && !cloudModel.MatchString(r.Model)) {
		return "", "", invalid
	}
	hasIdentity := id != (CloudIdentity{})
	if hasIdentity && (id.RouteID != r.ID || id.Revision != r.Revision || id.Model != r.Model || id.Principal == "") {
		return "", "", invalid
	}
	switch r.Kind {
	case "openai":
		if !hasIdentity && r.Origin == "https://api.openai.com" {
			return r.Origin + "/v1/responses", "", nil
		}
	case "anthropic":
		if !hasIdentity && r.Origin == "https://api.anthropic.com" {
			return r.Origin + "/v1/messages", "", nil
		}
	case "gemini":
		if !hasIdentity && r.Origin == "https://generativelanguage.googleapis.com" {
			return r.Origin + "/v1beta/models/" + r.Model + ":streamGenerateContent?alt=sse", "", nil
		}
	case "azure-openai":
		if !azureOrigin.MatchString(r.Origin) {
			break
		}
		if hasIdentity {
			for _, v := range []string{id.Tenant, id.Principal} {
				u, e := uuid.Parse(v)
				if e != nil || u == uuid.Nil || u.String() != v {
					return "", "", invalid
				}
			}
			if id.Region != "" || id.Project != "" {
				break
			}
			authority = "https://login.microsoftonline.com/" + id.Tenant + "/oauth2/v2.0/token"
		}
		return r.Origin + "/openai/v1/responses", authority, nil
	case "bedrock":
		if !awsRegion.MatchString(id.Region) || !awsRole.MatchString(id.Principal) || id.Project != "" || id.Tenant != "" ||
			r.Origin != "https://bedrock-runtime."+id.Region+".amazonaws.com" || len(r.Model) > 192 || !awsModel.MatchString(r.Model) {
			break
		}
		return r.Origin + "/model/" + r.Model + "/converse-stream", "https://sts." + id.Region + ".amazonaws.com/", nil
	case "vertex-ai":
		account, suffix, ok := strings.Cut(id.Principal, "@")
		if !ok || !vertexProject.MatchString(account) || suffix != id.Project+".iam.gserviceaccount.com" || id.Tenant != "" ||
			!vertexProject.MatchString(id.Project) || !vertexRegion.MatchString(id.Region) || r.Origin != "https://"+id.Region+"-aiplatform.googleapis.com" {
			break
		}
		return r.Origin + "/v1/projects/" + id.Project + "/locations/" + id.Region + "/publishers/google/models/" + r.Model + ":streamGenerateContent?alt=sse", "https://oauth2.googleapis.com/token", nil
	}
	return "", "", invalid
}

// BindCloud retains the DNS pin and one-use restriction from bind. Only
// internally derived endpoints can replace the approved root path.
func (r *Router) BindCloud(ctx context.Context, s contract.Scope, expected Route, id CloudIdentity) (CloudBinding, error) {
	endpoint, authority, err := CloudEndpoints(expected, id)
	if err != nil || (authority != "" && !expected.connection.Shared) {
		return CloudBinding{}, contract.ErrInvalidConnection
	}
	var result CloudBinding
	if authority != "" {
		if r == nil || r.Destinations == nil || r.GatewayOnly {
			return CloudBinding{}, errDestination
		}
		tr, err := r.Destinations.transport(ctx, strings.TrimSuffix(authority, "/"), "")
		if err != nil {
			return CloudBinding{}, err
		}
		identity := tr.(*boundTransport)
		target, _ := url.Parse(authority)
		identity.endpoint = *target
		identity.cloudKind = "identity"
		result.Identity = identity
	}
	tr, key, err := r.bindExpected(ctx, s, &expected)
	if err != nil {
		return CloudBinding{}, err
	}
	provider := tr.(*boundTransport)
	target, _ := url.Parse(endpoint)
	provider.endpoint = *target
	provider.cloudKind = expected.Kind
	result.Provider, result.Credential = provider, key
	return result, nil
}
