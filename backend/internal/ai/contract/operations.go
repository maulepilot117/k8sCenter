package contract

// Operation retains a correlation ID and ordered outcomes after the encrypted
// preview expires. No workload bodies, target names or identity claims.
type Operation struct {
	ID         string          `json:"operationId"`
	PlanID     string          `json:"planId"`
	ClusterID  string          `json:"clusterId"`
	Generation string          `json:"generation"`
	Items      []OperationItem `json:"items"`
}

type OperationItem struct {
	OperationID string `json:"operationId"`
	Status      string `json:"status"`
	ReceiptID   string `json:"receiptId,omitempty"`
	UID         string `json:"-"` // internal reconciliation pin
}
