package auth

import (
	"slices"
	"sync"
	"testing"
)

func TestGroupKeyRequestScope(t *testing.T) {
	groups := []string{"dev,ops", "a", "a"}
	ctx := ContextWithUser(t.Context(), &User{KubernetesGroups: groups})
	const want = "1:a1:a7:dev,ops"
	var wg sync.WaitGroup
	for range 26 {
		wg.Go(func() {
			if got := GroupKey(ctx, groups); got != want {
				t.Errorf("key %q, want %q", got, want)
			}
		})
	}
	wg.Wait()
	if !slices.Equal(groups, []string{"dev,ops", "a", "a"}) {
		t.Fatal("input was changed")
	}
	if GroupKey(ctx, []string{"a", "dev,ops", "a"}) != want {
		t.Fatal("permutation changed key")
	}
	if GroupKey(ctx, []string{"dev", "ops", "a", "a"}) == want {
		t.Fatal("comma collision")
	}
	groups[1] = "b"
	if GroupKey(ctx, groups) == want {
		t.Fatal("changed identity reused original encoding")
	}
	if GroupKey(ctx, []string{""}) == GroupKey(ctx, nil) {
		t.Fatal("empty group collision")
	}
}
