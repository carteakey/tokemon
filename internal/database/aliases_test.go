package database

import (
	"context"
	"testing"
)

func TestSetDisplayAliasesIsAllOrNothing(t *testing.T) {
	store := openCompletionTestStore(t)
	ctx := context.Background()
	if err := store.SetDisplayAlias(ctx, AliasKindModel, "model-a", "Before"); err != nil {
		t.Fatal(err)
	}
	err := store.SetDisplayAliases(ctx, []DisplayAlias{
		{Kind: AliasKindModel, Identity: "model-a", Alias: "After"},
		{Kind: AliasKindAccount, Identity: "account-1", Alias: "me@example.com"},
	})
	if err == nil {
		t.Fatal("invalid account alias was accepted")
	}
	aliases, err := store.DisplayAliases(ctx)
	if err != nil || len(aliases) != 1 || aliases[0].Alias != "Before" {
		t.Fatalf("aliases = %+v err = %v, want the original only", aliases, err)
	}
}
