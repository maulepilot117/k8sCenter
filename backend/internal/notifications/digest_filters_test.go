package notifications

import (
	"slices"
	"testing"
)

func TestDigestFiltersIsolatedPerEmailChannel(t *testing.T) {
	channels := []Channel{{ID: "a", Type: ChannelEmail}, {ID: "b", Type: ChannelEmail}, {ID: "c", Type: ChannelEmail}, {ID: "d", Type: ChannelSlack}}
	rules := []Rule{
		{ChannelID: "a", Enabled: true, SourceFilter: []Source{"shared"}},
		{ChannelID: "b", Enabled: true, SourceFilter: []Source{"shared"}, SeverityFilter: []Severity{"warning"}},
		{ChannelID: "a", Enabled: true, SourceFilter: []Source{"other"}, SeverityFilter: []Severity{"critical"}},
		{ChannelID: "a", SourceFilter: []Source{"disabled"}},
		{ChannelID: "d", Enabled: true, SourceFilter: []Source{"other"}},
	}
	filters := groupDigestFilters(channels, rules)
	if len(filters) != 3 || !slices.Equal(filters["a"].sources, []string{"shared", "other"}) || !slices.Equal(filters["a"].severities, []string{"critical"}) || !slices.Equal(filters["b"].sources, []string{"shared"}) || !slices.Equal(filters["b"].severities, []string{"warning"}) {
		t.Fatal(filters)
	}
	if f, ok := filters["c"]; !ok || f.sources != nil || f.severities != nil {
		t.Fatal("empty filters changed")
	}
}
