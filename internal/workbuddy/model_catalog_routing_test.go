package workbuddy

import (
	"testing"
	"time"
)

func TestCanonicalModelIDAndAggregation(t *testing.T) {
	if got := canonicalModelID("deepseek-v4.1-flash-sg"); got != "deepseek-v4.1-flash" {
		t.Fatalf("canonicalModelID(-sg) = %q, want deepseek-v4.1-flash", got)
	}
	if got := canonicalModelID("hy4flash-free"); got != "hy4flash" {
		t.Fatalf("canonicalModelID(-free) = %q, want hy4flash", got)
	}
	if got := canonicalModelID("gpt-6.2-astra"); got != "gpt-6.2-astra" {
		t.Fatalf("canonicalModelID(gpt-6.2-astra) = %q, want unchanged", got)
	}

	paid := 0.11
	free := 0.0
	aggregated := aggregateCatalogModels([]CatalogModel{
		{ID: "deepseek-v4.1-flash-sg", Name: "Deepseek-V4.1-Flash", CreditRate: &paid},
		{ID: "deepseek-v4.1-flash", Name: "Deepseek-V4.1-Flash (free)", CreditRate: &free},
		{ID: "gpt-6.2-astra", Name: "GPT-6.2-Astra", CreditRate: &paid},
	})
	if len(aggregated) != 2 {
		t.Fatalf("aggregated len = %d, want 2", len(aggregated))
	}
	if aggregated[0].ID != "deepseek-v4.1-flash" || aggregated[0].CreditRate == nil || *aggregated[0].CreditRate != 0 {
		t.Fatalf("aggregated[0] = %+v, want canonical free model selected", aggregated[0])
	}
	if aggregated[1].ID != "gpt-6.2-astra" {
		t.Fatalf("aggregated[1].ID = %q, want gpt-6.2-astra", aggregated[1].ID)
	}
}

func TestResolveUpstreamCatalogModelPriority(t *testing.T) {
	paid := 0.11
	free := 0.0
	now := time.Now().UTC()
	storedWithFree := credential{
		Site: "workbuddy-ai",
		ModelSnapshot: &modelSnapshot{
			AuthID: "auth-1", Site: "workbuddy-ai", CapturedAt: now,
			Models: []CatalogModel{
				{ID: "deepseek-v4.1-flash-sg", Name: "Deepseek-V4.1-Flash", CreditRate: &paid},
				{ID: "deepseek-v4.1-flash", Name: "Deepseek-V4.1-Flash (free)", CreditRate: &free},
			},
		},
	}
	if got := resolveUpstreamCatalogModel(storedWithFree, "auth-1", "deepseek-v4.1-flash"); got != "deepseek-v4.1-flash" {
		t.Fatalf("with free available: got %q, want deepseek-v4.1-flash", got)
	}
	if got := resolveUpstreamCatalogModel(storedWithFree, "auth-1", "deepseek-v4.1-flash-sg"); got != "deepseek-v4.1-flash-sg" {
		t.Fatalf("explicit region suffix: got %q, want deepseek-v4.1-flash-sg", got)
	}

	storedPaidOnly := credential{
		Site: "workbuddy-ai",
		ModelSnapshot: &modelSnapshot{
			AuthID: "auth-1", Site: "workbuddy-ai", CapturedAt: now,
			Models: []CatalogModel{
				{ID: "deepseek-v4.1-flash-sg", Name: "Deepseek-V4.1-Flash", CreditRate: &paid},
			},
		},
	}
	if got := resolveUpstreamCatalogModel(storedPaidOnly, "auth-1", "deepseek-v4.1-flash"); got != "deepseek-v4.1-flash-sg" {
		t.Fatalf("fallback to region model: got %q, want deepseek-v4.1-flash-sg", got)
	}
}
