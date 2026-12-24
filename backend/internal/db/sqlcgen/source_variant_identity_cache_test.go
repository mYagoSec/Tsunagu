package sqlcgen

import "testing"

func TestWithTxSharesSourceVariantIdentitySchemaCache(t *testing.T) {
	queries := New(nil)
	txQueries := queries.WithTx(nil)

	if queries.sourceVariantIdentityCache == nil {
		t.Fatal("New did not initialize the source-variant identity cache")
	}
	if txQueries.sourceVariantIdentityCache != queries.sourceVariantIdentityCache {
		t.Fatal("transaction-bound queries do not share the source-variant identity cache")
	}
}
