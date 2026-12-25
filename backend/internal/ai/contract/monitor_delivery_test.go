package contract

import "testing"

func TestMonitorDeliveryRule(t *testing.T) {
	const id = "bc800d06-c110-4b76-a897-c7359a4fda53"
	for rule, want := range map[DeliveryRule]bool{
		{}: true, {Incident: true}: true,
		{Incident: true, ChannelID: id, RecipientID: "owner"}:  true,
		{ChannelID: id, RecipientID: "owner"}:                  false,
		{Incident: true, ChannelID: id}:                        false,
		{Incident: true, RecipientID: "owner"}:                 false,
		{Incident: true, ChannelID: "*", RecipientID: "owner"}: false,
	} {
		if rule.Valid() != want {
			t.Errorf("unexpected validity %#v", rule)
		}
	}
}
