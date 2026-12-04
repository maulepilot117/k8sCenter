package auth

import "testing"

// LeavesNoAdmin is the rule every UserStore's DeleteLeavingAnAdmin applies:
// a local admin always remains, and one able to sign in remains whenever the
// account being deleted could.
func TestLeavesNoAdmin(t *testing.T) {
	phc := "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"
	admin := func(id string, signsIn bool) UserRecord {
		u := UserRecord{ID: id, Roles: []string{"admin"}}
		if signsIn {
			u.PasswordPHC = &phc
		}
		return u
	}
	viewer := UserRecord{ID: "v", Roles: []string{"viewer"}, PasswordPHC: &phc}
	canSignIn := func(u UserRecord) bool { return u.PasswordPHC != nil }

	for _, tc := range []struct {
		name   string
		target UserRecord
		others []UserRecord
		want   bool
	}{
		{"a viewer, with no admin left able to sign in", viewer, []UserRecord{admin("a", false)}, false},
		{"a viewer, with no admin at all", viewer, nil, false},
		{"the only admin, able to sign in", admin("t", true), []UserRecord{viewer}, true},
		{"the only admin, awaiting enrollment", admin("t", false), []UserRecord{viewer}, true},
		{"the last admin able to sign in", admin("t", true), []UserRecord{admin("a", false)}, true},
		{"an admin awaiting enrollment, others awaiting too", admin("t", false), []UserRecord{admin("a", false)}, false},
		{"an admin while another can sign in", admin("t", true), []UserRecord{admin("a", true)}, false},
		{"an admin awaiting enrollment while another can sign in", admin("t", false), []UserRecord{admin("a", true)}, false},
	} {
		if got := LeavesNoAdmin(tc.target, tc.others, canSignIn); got != tc.want {
			t.Errorf("%s: LeavesNoAdmin = %v; want %v", tc.name, got, tc.want)
		}
	}
}
