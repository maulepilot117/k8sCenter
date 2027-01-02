// Command access-inventory prints a consistent read-only snapshot for migration
// review. It never runs schema migrations, contacts a cluster or reads tokens.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/store"
)

type account struct {
	ID       string   `json:"id"`
	Login    string   `json:"login"`
	Username string   `json:"kubernetesUsername"`
	Groups   []string `json:"kubernetesGroups"`
	Roles    []string `json:"applicationRoles"`
}
type target struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Local      bool   `json:"local"`
	Generation string `json:"generation"`
}
type proposed struct {
	ID          string          `json:"principalId"`
	Provider    string          `json:"provider"`
	Instance    string          `json:"providerInstance"`
	Username    string          `json:"kubernetesUsername"`
	GroupIDs    []string        `json:"groupIds"`
	DisplayName string          `json:"displayName"`
	State       string          `json:"state"`
	Sources     []access.Source `json:"sources"`
}
type groupKey struct {
	ID       string `json:"groupId"`
	Provider string `json:"provider"`
	Instance string `json:"providerInstance"`
	Name     string `json:"key"`
}
type report struct {
	AsOf               time.Time         `json:"asOf"`
	InstallationID     string            `json:"installationId"`
	Revision           int64             `json:"revision"`
	Targets            []target          `json:"registeredTargets"`
	Accounts           []account         `json:"legacyLocalAccounts"`
	LocalPrincipals    map[string]string `json:"principalByLocalAccountId"`
	Groups             []groupKey        `json:"groups"`
	Proposals          []proposed        `json:"shadowOnly"`
	Unobserved         []string          `json:"unobservedLocalIds"`
	AliasConflicts     []string          `json:"sharedKubernetesUsernames"`
	SharedDefaultGroup []string          `json:"localIdsWithDefaultGroup"`
}

func review(at time.Time, users []account, targets []target, s access.Snapshot) report {
	r := report{AsOf: at, InstallationID: s.InstallationID, Revision: s.Revision, Accounts: slices.Clone(users), Targets: targets,
		LocalPrincipals: map[string]string{}, Groups: []groupKey{},
		Proposals: []proposed{}, Unobserved: []string{}, AliasConflicts: []string{}, SharedDefaultGroup: []string{}}
	// An OIDC provider can use sub as the legacy alias or display name.
	// Count collisions on exact raw values but replace matching output fields
	// with a report-local label, even for another account sharing that alias.
	redacted := map[string]string{}
	for _, p := range s.Principals {
		if p.Provider != "local" && p.Subject != "" && redacted[p.Subject] == "" {
			redacted[p.Subject] = fmt.Sprintf("<external subject %d>", len(redacted)+1)
		}
	}
	safe := func(v string) string {
		if label, ok := redacted[v]; ok {
			return label
		}
		return v
	}
	for _, g := range s.Groups {
		r.Groups = append(r.Groups, groupKey{ID: g.ID, Provider: g.Provider, Instance: g.Instance, Name: safe(g.Name)})
	}
	memberships := map[string][]string{}
	for _, m := range s.Memberships {
		memberships[m.PrincipalID] = append(memberships[m.PrincipalID], m.GroupID)
	}
	counts := map[string]int{}
	localAliases := map[string]string{}
	for idx, u := range users {
		localAliases[u.ID] = u.Username
		counts[u.Username]++
		r.Accounts[idx].Username = safe(u.Username)
		r.Accounts[idx].Login = safe(u.Login)
		r.Accounts[idx].Groups = slices.Clone(u.Groups)
		for j, g := range u.Groups {
			r.Accounts[idx].Groups[j] = safe(g)
		}
	}
	sourcesByPrincipal := access.ResolveAllShadow(s, at)
	for _, p := range s.Principals {
		alias := p.KubernetesUsername
		if p.Provider == "local" && p.Instance == "local" {
			// The live local mapping supersedes an older sign-in observation.
			// A linked local account and principal are one identity.
			if current, ok := localAliases[p.Subject]; ok {
				r.LocalPrincipals[p.Subject] = p.ID
				alias = current
			}
		} else {
			counts[alias]++
		}
		state := "current"
		switch {
		case p.Suspended:
			state = "suspended"
		case p.ObservedAt.After(at) || (p.Provider != "local" && (p.ExpiresAt == nil || !p.ExpiresAt.After(at))):
			state = "needs-fresh-sign-in"
		}
		sources := sourcesByPrincipal[p.ID]
		if sources == nil {
			sources = []access.Source{}
		}
		r.Proposals = append(r.Proposals, proposed{
			ID: p.ID, Provider: p.Provider, Instance: p.Instance, DisplayName: safe(p.DisplayName),
			Username: safe(alias), GroupIDs: append([]string{}, memberships[p.ID]...), State: state, Sources: sources,
		})
	}
	for _, u := range users {
		if _, ok := r.LocalPrincipals[u.ID]; !ok {
			r.Unobserved = append(r.Unobserved, u.ID)
		}
		if slices.Contains(u.Groups, "k8scenter:users") {
			r.SharedDefaultGroup = append(r.SharedDefaultGroup, u.ID)
		}
	}
	for alias, count := range counts {
		if alias != "" && count > 1 {
			r.AliasConflicts = append(r.AliasConflicts, safe(alias))
		}
	}
	slices.Sort(r.AliasConflicts)
	return r
}

func inventory(ctx context.Context, db *pgx.Conn) (report, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return report{}, err
	}
	defer tx.Rollback(ctx)
	var at time.Time
	if err = tx.QueryRow(ctx, "SELECT transaction_timestamp()").Scan(&at); err != nil {
		return report{}, err
	}
	s, err := store.ReadShadowSnapshot(ctx, tx)
	if err != nil {
		return report{}, err
	}
	// Deliberately list columns. Passwords, CA data, subjects and credential
	// blobs are not part of the operator report.
	rows, err := tx.Query(ctx, "SELECT id,username,k8s_username,k8s_groups,roles FROM local_users ORDER BY id")
	if err != nil {
		return report{}, err
	}
	users, err := pgx.CollectRows(rows, pgx.RowToStructByPos[account])
	if err != nil {
		return report{}, err
	}
	rows, err = tx.Query(ctx, "SELECT id,name,is_local,created_at FROM clusters ORDER BY id")
	if err != nil {
		return report{}, err
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target, error) {
		var t target
		var created time.Time
		if err := row.Scan(&t.ID, &t.Name, &t.Local, &created); err != nil {
			return t, err
		}
		t.Generation = created.UTC().Format(time.RFC3339Nano)
		if t.Local {
			t.Generation = "local"
		}
		return t, nil
	})
	if err != nil {
		return report{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return report{}, err
	}
	return review(at.UTC(), users, targets, s), nil
}

func run(ctx context.Context, url string, out io.Writer) error {
	if url == "" {
		return errors.New("set KUBECENTER_INVENTORY_DATABASE_URL to a read-only PostgreSQL connection")
	}
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		return errors.New("cannot connect to inventory database")
	}
	defer db.Close(ctx)
	r, err := inventory(ctx, db)
	if err != nil {
		return errors.New("cannot read inventory: check schema migrations, database availability and SELECT permissions")
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func main() {
	if len(os.Args) == 4 && os.Args[1] == "diff" {
		if err := compareFiles(os.Args[2], os.Args[3], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: access-inventory [diff before.json after.json]")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	err := run(ctx, os.Getenv("KUBECENTER_INVENTORY_DATABASE_URL"), os.Stdout)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
