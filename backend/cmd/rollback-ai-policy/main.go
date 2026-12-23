// Command rollback-ai-policy performs the offline rollback documented in
// internal/store/migrations/NOTES.txt. It never runs startup migrations.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/kubecenter/kubecenter/internal/store"
)

func main() {
	if len(os.Args) != 1 || os.Getenv("KUBECENTER_ROLLBACK_DATABASE_URL") == "" {
		log.Fatal("set KUBECENTER_ROLLBACK_DATABASE_URL and run rollback-ai-policy without arguments")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := store.RollbackAIPolicyMigration(ctx, os.Getenv("KUBECENTER_ROLLBACK_DATABASE_URL")); err != nil {
		log.Fatal(err)
	}
	log.Print("rolled back migration 000045 to clean version 44")
}
