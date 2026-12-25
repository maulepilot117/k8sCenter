package ai

// Operations is installation-wide, administrator-only telemetry. No tenant,
// identity, provider endpoint, target, conversation or credential belongs here.
type Operations struct {
	Pressure         PressureStatus `json:"pressure"`
	WorkerEnabled    bool           `json:"workerEnabled"`
	WorkerRecent     bool           `json:"workerRecent"`
	PoolInUse        int32          `json:"poolInUse"`
	PoolMax          int32          `json:"poolMax"`
	RetainedBytes    int64          `json:"retainedBytes"`
	LimitBytes       int64          `json:"limitBytes"`
	Queued           int            `json:"queued"`
	Running          int            `json:"running"`
	Waiting          int            `json:"waiting"`
	ProviderFailures int            `json:"providerFailures"`
}
