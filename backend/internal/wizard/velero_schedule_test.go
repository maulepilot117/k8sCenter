package wizard

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var unstructuredBool = unstructured.NestedBool

// TestVeleroScheduleInputValidateCronGuard pins the robfig/cron v3.0.1 panic
// on a bare time-zone prefix: Validate must return a schedule field error,
// never panic. Removing the guard in parseScheduleCron makes this test panic.
func TestVeleroScheduleInputValidateCronGuard(t *testing.T) {
	for _, sched := range []string{"CRON_TZ=UTC", "TZ=UTC", "CRON_TZ=", "TZ=", "TZ=UTC\t"} {
		t.Run(sched, func(t *testing.T) {
			in := &VeleroScheduleInput{Name: "nightly", Schedule: sched}
			errs := in.Validate()
			if len(errs) != 1 || errs[0].Field != "schedule" {
				t.Fatalf("want one schedule field error, got %+v", errs)
			}
		})
	}

	ok := &VeleroScheduleInput{Name: "nightly", Schedule: "CRON_TZ=UTC 0 3 * * *"}
	if errs := ok.Validate(); len(errs) != 0 {
		t.Fatalf("valid zoned schedule rejected: %+v", errs)
	}
}

// The wizard YAML preview must carry file-system backup, or a reviewed apply
// produces backups with no volume data on clusters without a snapshot provider.
func TestVeleroInputsEmitFsBackup(t *testing.T) {
	on := true
	b := (&VeleroBackupInput{Name: "b1", Namespace: "velero", DefaultVolumesToFsBackup: &on}).ToBackup()
	if v, found, _ := unstructuredBool(b.Object, "spec", "defaultVolumesToFsBackup"); !found || !v {
		t.Errorf("backup spec.defaultVolumesToFsBackup = %v (found %v), want true", v, found)
	}
	s := (&VeleroScheduleInput{Name: "n", Namespace: "velero", Schedule: "0 3 * * *", DefaultVolumesToFsBackup: &on}).ToSchedule()
	if v, found, _ := unstructuredBool(s.Object, "spec", "template", "defaultVolumesToFsBackup"); !found || !v {
		t.Errorf("schedule template.defaultVolumesToFsBackup = %v (found %v), want true", v, found)
	}
	none := (&VeleroBackupInput{Name: "b2", Namespace: "velero"}).ToBackup()
	if _, found, _ := unstructuredBool(none.Object, "spec", "defaultVolumesToFsBackup"); found {
		t.Error("an unset field must stay out of the spec so Velero's server default applies")
	}
}
