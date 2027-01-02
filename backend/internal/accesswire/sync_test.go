package accesswire

import (
	"strings"
	"testing"
)

func TestSnapshotRejectsPartialAndForeign(t *testing.T) {
	e := Entry{Namespace: "apps", NamespaceUID: "namespace", Role: "kc-reader", RoleUID: "role", RulesDigest: strings.Repeat("a", 64), BindingName: "kc-reader", BindingUID: "binding"}
	s := Snapshot{InstallationID: "installation", TargetID: "target", Generation: "local", Marker: "marker", Complete: true, Users: []string{}, Bindings: []Binding{{Entry: e, Groups: []string{}}}}
	s.Digest = s.ComputeDigest()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Snapshot){
		func(s *Snapshot) { s.Users = nil },
		func(s *Snapshot) { s.Complete = false },
		func(s *Snapshot) { s.Bindings[0].Groups = nil },
		func(s *Snapshot) { s.Bindings[0].Groups = []string{"system:masters"} },
		func(s *Snapshot) { s.Bindings = append(s.Bindings, s.Bindings[0]) },
		func(s *Snapshot) { s.Bindings[0].Entry.Namespace = "" },
		func(s *Snapshot) {
			s.Users = []string{"k8sc:u:" + strings.Repeat("a", 64), "k8sc:u:" + strings.Repeat("a", 64)}
		},
		func(s *Snapshot) { s.Users = make([]string, MaxNames+1) },
	} {
		tmp := s
		tmp.Bindings = []Binding{s.Bindings[0]}
		mutate(&tmp)
		tmp.Digest = tmp.ComputeDigest()
		if tmp.Validate() == nil {
			t.Fatal("accepted malformed snapshot")
		}
	}
	s.Revision++
	if s.Validate() == nil {
		t.Fatal("accepted stale digest")
	}
}
