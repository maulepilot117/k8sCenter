package contract

// WindowSummary is the only log content retained for a monitor run.
// Bytes includes timestamps, skipped records and duplicates. Lines and
// Errors count sampled unique entries. A ceiling implies possible loss.
type WindowSummary struct {
	Lines     int  `json:"lines"`
	Errors    int  `json:"errors"`
	Bytes     int  `json:"bytes"`
	Truncated bool `json:"truncated"`
}
