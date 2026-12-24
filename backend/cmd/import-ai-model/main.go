// Command import-ai-model imports one previously verified operator report.
// It neither probes a provider nor runs migrations.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/store"
)

func readReport(in io.Reader) (store.AIModelReport, error) {
	const limit = 64 << 10
	var report store.AIModelReport
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	defer clear(data)
	if err != nil || len(data) > limit || json.Unmarshal(data, &report, json.RejectUnknownMembers(true)) != nil || report.ConnectionID == "" {
		return store.AIModelReport{}, errors.New("invalid AI model report")
	}
	return report, nil
}

func main() {
	raw := os.Getenv("KUBECENTER_AI_MODEL_DATABASE_URL")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || len(u.Path) < 2 || u.Query().Has("dbname") {
		fmt.Fprintln(os.Stderr, "Provide KUBECENTER_AI_MODEL_DATABASE_URL with an explicit database name")
		os.Exit(1)
	}
	report, err := readReport(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Invalid AI model report")
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	conn, err := pgx.Connect(ctx, raw)
	if err == nil {
		err = store.ImportAIModel(ctx, conn, report)
		_ = conn.Close(ctx)
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "AI model import failed")
		os.Exit(1)
	}
}
