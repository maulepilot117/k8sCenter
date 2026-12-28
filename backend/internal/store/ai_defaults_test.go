package store

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIEncryptedGrantDefaults(t *testing.T) {
	keys := aiKeyring{Active: 1, Keys: map[int]string{1: strings.Repeat("k", 32)}}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: uuid.NewString(), RouteRev: 1, Assignments: []contract.Assignment{
		{ID: uuid.NewString(), AgentID: uuid.NewString(), AgentRev: 3, Model: "local", DefaultFor: []string{"workload"}, AutoReadWorkload: true},
		{ID: uuid.NewString(), AgentID: "sre", AgentRev: 1, Model: "local"},
	}}
	raw, version, err := keys.sealGrant("owner", "binding", "local", 5, grant, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := keys.openGrant(encryptedGrant{owner: "owner", binding: "binding", generation: "local", revision: 5, id: grant.ID, route: grant.RouteID, routeRev: 1, version: version, ciphertext: raw})
	if err != nil || !reflect.DeepEqual(grant, got.Grant) {
		t.Fatal("assignment defaults did not survive encrypted storage", err)
	}
}
