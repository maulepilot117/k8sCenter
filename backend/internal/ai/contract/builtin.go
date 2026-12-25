package contract

// BuiltinAgent contains only catalog metadata. The route, model, audience
// and target permissions must all come from an explicit installation grant.
func BuiltinAgent(id string) (AgentRevision, bool) {
	c := AgentConfig{MaxLevel: 1, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 1 << 20}
	switch id {
	case "general":
		c.Name = "General Assistant"
		c.Description = "Answer questions about explicitly selected Kubernetes resources."
		c.Instructions = "Explain the supplied evidence, cite its sources and flag missing facts. Do not propose writes."
	case "sre":
		c.Name = "SRE"
		c.Description = "Correlate deployment status, events and dependencies."
		c.Instructions = "Explain likely causes using authorized evidence. Distinguish observations from hypotheses and identify missing sources."
		c.Tools = []ToolRef{{"deployment-status", 1}, {"events", 1}, {"dependency-graph", 1}}
	case "networking":
		c.Name = "Networking"
		c.Description = "Inspect Service configuration, EndpointSlice readiness and NetworkPolicy rules."
		c.Instructions = "Use connectivity on a Service or EndpointSlice and network-policy on a NetworkPolicy. Cite only observed counts. A single slice or policy cannot establish reachability or effective access. Identify missing evidence."
		c.Tools = []ToolRef{{"connectivity", 1}, {"network-policy", 1}}
	case "storage":
		c.Name = "Storage"
		c.Description = "Compare requested and bound PersistentVolumeClaim capacity."
		c.Instructions = "Use volume on a PersistentVolumeClaim. Explain binding phase and compare requested bytes with reported capacity when available. Do not infer usage, free space or underlying volume health."
		c.Tools = []ToolRef{{"volume", 1}}
	case "deployment":
		c.Name = "Deployment"
		c.Description = "Draft a Deployment and its optional ClusterIP Service for human review."
		c.Instructions = "Use authorized evidence to draft a namespaced Deployment and optional matching ClusterIP Service. Separate observed dependencies from predicted effects. Explain risks and missing evidence. Never claim a change was approved or applied."
		c.MaxLevel = 2
		c.Tools = []ToolRef{{"deployment-status", 1}, {"events", 2}, {"dependency-graph", 1}, {"rollout", 1}}
	default:
		return AgentRevision{}, false
	}
	return AgentRevision{ID: id, Revision: 1, ActiveRev: 1, State: "published", Action: "seed", OwnerID: "system", PublisherID: "system", Config: c}, true
}
