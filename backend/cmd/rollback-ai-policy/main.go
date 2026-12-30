// Command rollback-ai-policy performs the offline rollback documented in
// internal/store/migrations/NOTES.txt. It never runs startup migrations.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/kubecenter/kubecenter/internal/store"
)

func main() {
	from := flag.Int("from", 45, "AI schema version to roll back by one step (45 through 68)")
	flag.Parse()
	url := os.Getenv("KUBECENTER_ROLLBACK_DATABASE_URL")
	if flag.NArg() != 0 || url == "" || *from < 45 || *from > 68 {
		log.Fatal("set KUBECENTER_ROLLBACK_DATABASE_URL and specify -from 45 through 68")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rollback := store.RollbackAIPolicyMigration
	switch *from {
	case 68:
		rollback = store.RollbackAIScaleApprovalMigration
	case 67:
		rollback = store.RollbackAIAccessTransitionMigration
	case 66:
		rollback = store.RollbackAIModelAccessMigration
	case 65:
		rollback = store.RollbackAIRunLimitsMigration
	case 64:
		rollback = store.RollbackAISimulationMigration
	case 63:
		rollback = store.RollbackAIWorkflowsMigration
	case 62:
		rollback = store.RollbackAIMCPMigration
	case 61:
		rollback = store.RollbackAIAnalysisMigration
	case 60:
		rollback = store.RollbackAIKnowledgeMigration
	case 59:
		rollback = store.RollbackAIPauseMigration
	case 58:
		rollback = store.RollbackAICollectionMigration
	case 57:
		rollback = store.RollbackAIMonitorsMigration
	case 56:
		rollback = store.RollbackAIContentQuotaMigration
	case 55:
		rollback = store.RollbackAIApprovalsMigration
	case 54:
		rollback = store.RollbackAIPlansMigration
	case 53:
		rollback = store.RollbackAIThreadsMigration
	case 52:
		rollback = store.RollbackAISettingsMigration
	case 51:
		rollback = store.RollbackAIAgentsMigration
	case 50:
		rollback = store.RollbackAIConsentMigration
	case 49:
		rollback = store.RollbackAIJobsMigration
	case 48:
		rollback = store.RollbackAIUsageMigration
	case 47:
		rollback = store.RollbackAIConnectionsMigration
	case 46:
		rollback = store.RollbackAIAuditMigration
	}
	if err := rollback(ctx, url); err != nil {
		log.Fatal(err)
	}
	log.Printf("rolled back migration %06d to clean version %d", *from, *from-1)
}
