package contract

const (
	SharedCredential = "shared_credential"
	PersonalKey      = "personal_key"
	ModelChat        = "chat"
	ModelSummaries   = "summaries"
)

// ModelAccess is a server-side model choice, never a Kubernetes permission.
// Route is the effective payer's connection after resolution. Template is
// always the pinned administrator-owned provider. Governance is read live.
type ModelAccess struct {
	ID                                        string
	Revision                                  int64
	OwnerID, ClusterID, BindingID, Generation string
	RouteID, TemplateID                       string
	RouteRev, TemplateRev                     int64
	Model, Billing, DataScope                 string
	Audience                                  []string
	PolicyID                                  string
	PolicyRev                                 int64
	Governed, BudgetRequired                  bool
}

// ModelDefault pins one user selection. Only personal billing supplies a
// route. Revision is the expected default revision (zero on first selection).
type ModelDefault struct {
	AccessID            string
	AccessRev, Revision int64
	RouteID             string
	RouteRev            int64
}
