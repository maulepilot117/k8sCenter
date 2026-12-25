package store

import "testing"

func TestAIAnalysisMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(60); err != nil {
		t.Fatal(err)
	}
	for n := range 2 {
		if err := m.Migrate(61); err != nil {
			t.Fatal(err)
		}
		s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
		for _, id := range []string{"security", "compliance", "cost-optimization"} {
			a, err := s.Agent(ctx, id, 1)
			if err != nil || a.OwnerID != "system" || a.ActiveRev != 1 || a.State != "published" || a.Config.MaxLevel != 1 {
				t.Fatal(id, err)
			}
		}
		if !columnExists(t, pool, "ai_knowledge_content", "annotated") {
			t.Fatal("missing annotation guard")
		}
		if n == 0 {
			if err := RollbackAIAnalysisMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 60 || columnExists(t, pool, "ai_knowledge_content", "annotated") {
				t.Fatal(v, dirty, err)
			}
			continue
		}
		item, err := s.PutKnowledge(ctx, knowledgeFixture(t, s))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, "UPDATE ai_knowledge_content SET annotated=true WHERE id=$1", item.ID); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIAnalysisMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatal("allowed downgrade with annotations", err)
		}
		if _, err = pool.Exec(ctx, "UPDATE ai_knowledge_content SET annotated=false WHERE id=$1", item.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, "UPDATE ai_agents SET disable_epoch=1 WHERE id='security'"); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIAnalysisMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatal("discarded specialist history", err)
		}
		if v, dirty, err := m.Version(); err != nil || dirty || v != 61 {
			t.Fatal(v, dirty, err)
		}
	}
}
