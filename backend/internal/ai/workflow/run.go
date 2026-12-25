package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var errRun = errors.New("workflow run or lineage unavailable")

type values = map[string]json.RawMessage

func (p plan) checkedOutput(i int, r Result) (values, error) {
	step := p.Steps[i]
	schema := p.adapters[step.ToolID].Output
	var fields values
	if r.Step != step.ID || r.ToolID != step.ToolID || r.Digest != step.Digest ||
		len(r.Output) > 4096 || !strict(r.Output, &fields) || len(fields) != len(schema.Required) {
		return nil, errRun
	}
	for key, prop := range schema.Properties {
		if literalKind(fields[key]) != prop.Type {
			return nil, errRun
		}
	}
	return fields, nil
}

// Resolve only validated scalar outputs of the exact preceding steps.
func (p plan) arguments(i int, prior []Result) (json.RawMessage, error) {
	outputs := make(map[string]values, len(prior))
	for n, r := range prior {
		fields, err := p.checkedOutput(n, r)
		if err != nil {
			return nil, err
		}
		outputs[r.Step] = fields
	}
	args := values{}
	for key, in := range p.Steps[i].Inputs {
		if in.Value != nil {
			args[key] = in.Value
		} else {
			args[key] = outputs[in.From][in.Field]
		}
	}
	return json.Marshal(args)
}

// Synthetic exercises every mapping locally. It needs neither credentials
// nor a transport and never uses a real user's outputs.
func Synthetic(w Workflow, allowed []Tool) ([]Result, error) {
	p, err := recheck(w, allowed)
	if err != nil {
		return nil, err
	}
	results := make([]Result, 0, len(p.Steps))
	for i, s := range p.Steps {
		if _, err := p.arguments(i, results); err != nil {
			return nil, err
		}
		fields := map[string]any{}
		for key, prop := range p.adapters[s.ToolID].Output.Properties {
			if prop.Type == "boolean" {
				fields[key] = false
			} else {
				fields[key] = 0
			}
		}
		data, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		out := Result{Step: s.ID, ToolID: s.ToolID, Digest: s.Digest, Output: data}
		if _, err := p.checkedOutput(i, out); err != nil {
			return nil, err
		}
		results = append(results, out)
	}
	return results, nil
}

// Prepare binds a consent preview to a ready snapshot. Failed or interrupted
// attempts may already have reserved more than the completed steps cost.
func Prepare(w Workflow, allowed []Tool, r Run) (Step, json.RawMessage, error) {
	p, args, err := prepare(w, allowed, r)
	if err != nil {
		return Step{}, nil, err
	}
	return p.Steps[r.Next], args, nil
}

func prepare(w Workflow, allowed []Tool, r Run) (plan, json.RawMessage, error) {
	p, err := recheck(w, allowed)
	if err != nil {
		return plan{}, nil, err
	}
	if r.ID == "" || r.WorkflowID != p.ID || r.Version != p.Version || r.State != "ready" || r.Epoch < 1 || !r.ExpiresAt.After(time.Now()) ||
		r.Next != len(r.Results) || r.Next >= len(p.Steps) || r.Budget != p.Budget || len(r.Credentials) != len(p.Required) {
		return plan{}, nil, errRun
	}
	for _, tool := range allowed {
		if _, used := p.adapters[tool.ID]; used && (tool.CredentialVersion <= 0 || r.Credentials[tool.ID] != tool.CredentialVersion) {
			return plan{}, nil, errRun
		}
	}
	minimum := 0
	for _, s := range p.Steps[:r.Next] {
		minimum += s.Timeout
	}
	step := p.Steps[r.Next]
	if r.Spent < minimum || r.Spent > r.Budget-step.Timeout {
		return plan{}, nil, errRun
	}
	args, err := p.arguments(r.Next, r.Results)
	return p, args, err
}

// ValidateResult checks the output for the step authorized by the pre-claim
// snapshot. The store separately fences the live lease on completion.
func ValidateResult(w Workflow, allowed []Tool, r Run, out Result) error {
	p, _, err := prepare(w, allowed, r)
	if err != nil {
		return err
	}
	_, err = p.checkedOutput(r.Next, out)
	return err
}

// RunStep executes exactly one step using a lease already claimed by the
// caller. gate checks that lease, while r is the corresponding ready snapshot.
// The MCP client also checks the lease before each outbound disclosure.
func RunStep(ctx context.Context, w Workflow, allowed []Tool, r Run, gate func(context.Context) error, invoke func(context.Context, Step, json.RawMessage) (Result, error)) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if gate == nil || invoke == nil {
		return Result{}, errRun
	}
	step, args, err := Prepare(w, allowed, r)
	if err != nil {
		return Result{}, err
	}
	deadline := time.Now().Add(time.Duration(step.Timeout) * time.Second)
	if r.ExpiresAt.Before(deadline) {
		deadline = r.ExpiresAt
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := gate(ctx); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return Result{}, err
	}
	out, invokeErr := invoke(ctx, step, args)
	leaseErr := check()
	if invokeErr != nil {
		return Result{}, invokeErr
	}
	if leaseErr != nil {
		return Result{}, leaseErr
	}
	if err := ValidateResult(w, allowed, r, out); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return out, nil
}
