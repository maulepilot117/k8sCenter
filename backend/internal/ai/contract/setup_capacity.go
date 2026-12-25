package contract

// SetupCapacity describes the tightest remaining limit across all matching
// windows. Zero active windows leave zero capacity. This never reserves funds.
type SetupCapacity struct {
	Calls         int64 `json:"calls,string"`
	Tokens        int64 `json:"tokens,string"`
	Bytes         int64 `json:"bytes,string"`
	RequiresPrice bool  `json:"requiresPrice"`
}

func (c SetupCapacity) Allows(tokens, bytes int64) bool {
	return !c.RequiresPrice && c.Calls > 0 && tokens > 0 && bytes > 0 && c.Tokens >= tokens && c.Bytes >= bytes
}
