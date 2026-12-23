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
	from := flag.Int("from", 45, "AI schema version to roll back by one step (45, 46 or 47)")
	flag.Parse()
	url := os.Getenv("KUBECENTER_ROLLBACK_DATABASE_URL")
	if flag.NArg() != 0 || url == "" || *from < 45 || *from > 47 {
		log.Fatal("set KUBECENTER_ROLLBACK_DATABASE_URL and specify -from 45, 46 or 47")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rollback := store.RollbackAIPolicyMigration
	if *from == 47 {
		rollback = store.RollbackAIConnectionsMigration
	} else if *from == 46 {
		rollback = store.RollbackAIAuditMigration
	}
	if err := rollback(ctx, url); err != nil {
		log.Fatal(err)
	}
	log.Printf("rolled back migration %06d to clean version %d", *from, *from-1)
}
