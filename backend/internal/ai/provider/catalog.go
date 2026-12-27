package provider

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
)

const (
	catalogPageSize = 100
	catalogMaxPages = 4
)

// CatalogResult contains candidates only. A catalog cannot attest streaming,
// usage, or compatibility with our tool or structured-output protocols.
type CatalogResult struct {
	Models  []ai.Model `json:"models"`
	Partial bool       `json:"partial"`
	Manual  bool       `json:"manual"`
}

// Catalog performs metadata GETs only, separately from an authorized inference
// attempt. The backend must authorize the administrator and rebind the saved
// connection revision, DNS and credential to each exact endpoint. Never pass
// an ordinary HTTP client here. No redirects, retries, or provider-supplied URLs.
func Catalog(ctx context.Context, kind string, bind func(context.Context, string) (ai.CloudBinding, error)) (CatalogResult, error) {
	return catalog(ctx, kind, "", bind)
}

func catalog(ctx context.Context, kind, exact string, bind ai.MetadataBinder) (CatalogResult, error) {
	if err := ctx.Err(); err != nil {
		return CatalogResult{}, err
	}
	var endpoint, cursor string
	size := strconv.Itoa(catalogPageSize)
	var query url.Values
	switch kind {
	case "anthropic":
		endpoint, cursor = "https://api.anthropic.com/v1/models", "after_id"
		query = url.Values{"limit": {size}}
	case "openai":
		endpoint = "https://api.openai.com/v1/models"
	case "gemini":
		endpoint, cursor = "https://generativelanguage.googleapis.com/v1beta/models", "pageToken"
		query = url.Values{"pageSize": {size}}
	case "azure-openai", "bedrock", "vertex-ai", "ollama", "lm-studio", "vllm", "litellm", "openrouter", "custom":
		// Private, identity and gateway bindings pin an administrator-approved
		// model or deployment. Listing the vendor's entire inventory is unsafe.
		return CatalogResult{Manual: true}, nil
	default:
		return CatalogResult{}, errRejected
	}
	if bind == nil {
		return CatalogResult{}, errRejected
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result := CatalogResult{Models: []ai.Model{}}
	seen := map[string]bool{}
	cursors := map[string]bool{}
	for index := range catalogMaxPages {
		if err := ctx.Err(); err != nil {
			return CatalogResult{}, err
		}
		target := endpoint
		if len(query) > 0 {
			target += "?" + query.Encode()
		}
		page, next, err := fetchCatalog(ctx, kind, target, exact, bind)
		if ctx.Err() != nil {
			return CatalogResult{}, ctx.Err()
		}
		// An unsupported first page allows manual IDs. A broken next
		// page is a failed listing, never permission to skip membership.
		if index > 0 && err == ErrDiscoveryUnsupported {
			return CatalogResult{}, errProvider
		}
		if err != nil {
			return CatalogResult{}, err
		}
		for _, m := range page.Models {
			if seen[m.ID] {
				return CatalogResult{}, errProvider
			}
			seen[m.ID] = true
			result.Models = append(result.Models, m)
		}
		result.Partial = result.Partial || page.Partial
		if next == "" {
			return result, nil
		}
		if len(next) > 1024 || cursors[next] {
			return CatalogResult{}, errProvider
		}
		cursors[next] = true
		query.Set(cursor, next)
	}
	result.Partial = true
	return result, nil
}

func fetchCatalog(ctx context.Context, kind, target, exact string, bind ai.MetadataBinder) (CatalogResult, string, error) {
	b, err := bind(ctx, target)
	defer clear(b.Credential)
	if err != nil || b.Provider == nil || b.Identity != nil || len(b.Credential) == 0 {
		return CatalogResult{}, "", ErrAuthentication
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return CatalogResult{}, "", errRejected
	}
	req.Header.Set("Accept", "application/json")
	auth := cloudProtocol{kind: kind}
	if err := auth.authorize(req, nil, b); err != nil {
		return CatalogResult{}, "", providerError(err)
	}
	if err := ctx.Err(); err != nil {
		return CatalogResult{}, "", err
	}
	res, err := b.Provider.RoundTrip(req)
	if res == nil || res.Body == nil {
		return CatalogResult{}, "", errProvider
	}
	defer res.Body.Close()
	if err != nil {
		return CatalogResult{}, "", errProvider
	}
	switch res.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return CatalogResult{}, "", ErrDiscoveryUnsupported
	}
	media, _, parseErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || parseErr != nil || media != "application/json" || res.Header.Get("Content-Encoding") != "" {
		return CatalogResult{}, "", gatewayError(res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes || !validEvent(raw) {
		return CatalogResult{}, "", errProvider
	}
	var envelope struct {
		Error jsontext.Value `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error != nil {
		return CatalogResult{}, "", errProvider
	}
	page, next, err := decodeCatalog(kind, raw, exact, b.Credential)
	if err != nil {
		return CatalogResult{}, "", errProvider
	}
	// Refuse a credential reflected in an otherwise legal model ID or cursor.
	if bytes.Contains([]byte(next), b.Credential) {
		return CatalogResult{}, "", errProvider
	}
	for _, m := range page.Models {
		if bytes.Contains([]byte(m.ID), b.Credential) {
			return CatalogResult{}, "", errProvider
		}
	}
	return page, next, nil
}

// Match the direct providers' CloudEndpoints model grammar. For example,
// some OpenAI IDs containing ':' cannot be routed by this installation.
var catalogModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,191}$`)

func decodeCatalog(kind string, raw []byte, exact string, credential []byte) (CatalogResult, string, error) {
	var page CatalogResult
	if kind == "gemini" {
		// https://aistudio.google.com/api-reference/models/list-models
		var data struct {
			Models []struct {
				Name    string   `json:"name"`
				Input   int64    `json:"inputTokenLimit"`
				Output  int64    `json:"outputTokenLimit"`
				Methods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			Next string `json:"nextPageToken"`
		}
		if json.Unmarshal(raw, &data) != nil || data.Models == nil || len(data.Models) > catalogPageSize {
			return CatalogResult{}, "", errProvider
		}
		for _, m := range data.Models {
			if !slices.Contains(m.Methods, "generateContent") {
				continue
			}
			id, ok := strings.CutPrefix(m.Name, "models/")
			if !ok || !catalogModelID.MatchString(id) {
				page.Partial = true
				continue
			}
			model := ai.Model{ID: id}
			model.ContextLimit, model.PlanningLimit = catalogLimit(m.Input, m.Output)
			page.Models = append(page.Models, model)
		}
		return page, data.Next, nil
	}
	if kind == "openai" {
		// https://developers.openai.com/api/reference/resources/models/methods/list
		// One unpaginated list. Preflight examines the entire bounded
		// response but retains only the requested ID. The picker stays capped.
		var data struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &data) != nil || data.Data == nil {
			return CatalogResult{}, "", errProvider
		}
		seen := make(map[string]bool)
		for _, m := range data.Data {
			if exact != "" {
				if m.ID == "" || seen[m.ID] || bytes.Contains([]byte(m.ID), credential) {
					return CatalogResult{}, "", errProvider
				}
				seen[m.ID] = true
				if m.ID != exact {
					continue
				}
			}
			if len(page.Models) == catalogPageSize*catalogMaxPages {
				page.Partial = true
				break
			}
			if !catalogModelID.MatchString(m.ID) {
				page.Partial = true
				continue
			}
			page.Models = append(page.Models, ai.Model{ID: m.ID})
		}
		return page, "", nil
	}
	// https://platform.claude.com/docs/en/api/models/list
	var data struct {
		Data []struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Input  int64  `json:"max_input_tokens"`
			Output int64  `json:"max_tokens"`
		} `json:"data"`
		More bool   `json:"has_more"`
		Last string `json:"last_id"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Data == nil || len(data.Data) > catalogPageSize {
		return CatalogResult{}, "", errProvider
	}
	for _, m := range data.Data {
		if !catalogModelID.MatchString(m.ID) {
			page.Partial = true
			continue
		}
		model := ai.Model{ID: m.ID}
		if m.Type == "" || m.Type == "model" {
			model.ContextLimit, model.PlanningLimit = catalogLimit(m.Input, m.Output)
		}
		page.Models = append(page.Models, model)
	}
	if !data.More {
		return page, "", nil
	}
	if len(data.Data) == 0 || data.Last == "" || data.Last != data.Data[len(data.Data)-1].ID {
		return CatalogResult{}, "", errProvider
	}
	return page, data.Last, nil
}

// A single valid bound can only narrow an investigation plan. Probes and
// catalog responses still require both bounds for an observed context.
func catalogLimit(input, output int64) (contextLimit *int64, planningLimit int64) {
	validInput := input > 0 && input <= math.MaxInt32
	validOutput := output > 0 && output <= math.MaxInt32
	switch {
	case validInput && validOutput:
		return new(min(input, output)), 0
	case validInput:
		return nil, input
	case validOutput:
		return nil, output
	default:
		return nil, 0
	}
}
