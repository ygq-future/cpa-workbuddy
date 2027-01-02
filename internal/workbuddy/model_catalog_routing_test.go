package workbuddy

import (
	"errors"
	"net/http"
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
	if got := canonicalModelID("hy4.1-flash-paid"); got != "hy4.1-flash" {
		t.Fatalf("canonicalModelID(-paid) = %q, want hy4.1-flash", got)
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

	paidSuffix := aggregateCatalogModels([]CatalogModel{
		{ID: "hy4.1-flash-paid", Name: "HY4.1 Flash", CreditRate: &paid},
		{ID: "hy4.1-flash", Name: "HY4.1 Flash (free)", CreditRate: &free},
	})
	if len(paidSuffix) != 1 || paidSuffix[0].ID != "hy4.1-flash" || paidSuffix[0].CreditRate == nil || *paidSuffix[0].CreditRate != 0 {
		t.Fatalf("paid suffix aggregation = %+v, want canonical free model", paidSuffix)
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

func freeFallbackCredential(authID string, models []CatalogModel) credential {
	return credential{
		Site: "workbuddy-ai",
		ModelSnapshot: &modelSnapshot{
			AuthID: authID, Site: "workbuddy-ai", CapturedAt: time.Now().UTC().Add(-time.Minute), Models: models,
		},
	}
}

func freeFallbackBothModels() []CatalogModel {
	free := 0.0
	paid := 0.03
	freeTrue := true
	paidFalse := false
	return []CatalogModel{
		{ID: "deepseek-v4.1-flash", Name: "Deepseek-V4.1-Flash", CreditRate: &free, Free: &freeTrue},
		{ID: "deepseek-v4.1-flash-sg", Name: "Deepseek-V4.1-Flash", CreditRate: &paid, Free: &paidFalse},
	}
}

func TestResolveSmartUpstreamModelFreeQuotaFallback(t *testing.T) {
	s := New()
	defer s.Close()
	chosen, _ := selectSite("workbuddy-ai")
	now := time.Now()
	resetAt := now.Add(2 * time.Hour).UTC().Truncate(time.Second)
	acctA := freeFallbackCredential("auth-a", freeFallbackBothModels())
	acctB := freeFallbackCredential("auth-b", freeFallbackBothModels())
	acctSet := map[string]freeGuardAccount{}
	for _, pair := range []struct {
		id     string
		stored credential
	}{{"auth-a", acctA}, {"auth-b", acctB}} {
		acct, ok := newFreeGuardAccount(pair.id, "workbuddy-ai", pair.stored)
		if !ok {
			t.Fatalf("account %s snapshot rejected", pair.id)
		}
		acctSet[pair.id] = acct
	}
	s.replaceFreeGuardAccounts(acctSet)

	resolve := func(stored credential, authID, model string) (string, error) {
		return s.resolveSmartUpstreamModel(stored, authID, chosen, model, nil)
	}
	if got, err := resolve(acctA, "auth-a", "deepseek-v4.1-flash"); err != nil || got != "deepseek-v4.1-flash" {
		t.Fatalf("free available: got %q err=%v", got, err)
	}
	exhausted := &Error{
		Code: "transient_rate_limit", Message: "usage frequency limit",
		HTTPStatus: http.StatusTooManyRequests, UpstreamCode: "6004", modelResetAt: resetAt,
	}
	if !s.recordFreeQuotaCooldown("auth-a", "deepseek-v4.1-flash", exhausted) {
		t.Fatal("free quota cooldown was not recorded")
	}
	// A is exhausted while B still has free quota: A must not use its paid
	// variant; it returns a model-scoped 429 so CPA retries B.
	got, err := resolve(acctA, "auth-a", "deepseek-v4.1-flash")
	var detail *Error
	if got != "" || !errors.As(err, &detail) || detail.Code != "transient_rate_limit" ||
		detail.HTTPStatus != http.StatusTooManyRequests || detail.UpstreamCode != "6004" ||
		detail.RetryAfter == "" || detail.CredentialScoped {
		t.Fatalf("partial exhaustion: got %q err=%+v", got, err)
	}
	// Explicit variant requests keep exact routing regardless of cooldowns.
	if got, err := resolve(acctA, "auth-a", "deepseek-v4.1-flash-sg"); err != nil || got != "deepseek-v4.1-flash-sg" {
		t.Fatalf("explicit paid variant: got %q err=%v", got, err)
	}
	// B exhausts its free quota too: every account falls back to its own paid variant.
	if !s.recordFreeQuotaCooldown("auth-b", "deepseek-v4.1-flash", exhausted) {
		t.Fatal("second free quota cooldown was not recorded")
	}
	for _, tc := range []struct {
		id     string
		stored credential
	}{{"auth-a", acctA}, {"auth-b", acctB}} {
		if got, err := resolve(tc.stored, tc.id, "deepseek-v4.1-flash"); err != nil || got != "deepseek-v4.1-flash-sg" {
			t.Fatalf("%s all exhausted: got %q err=%v", tc.id, got, err)
		}
	}
	// A's usage window reopens: A immediately uses free again while B (still
	// exhausted) must wait for a free-capable account instead of using paid.
	s.freeQuotaMu.Lock()
	s.freeQuotas[modelCooldownKey{owner: "auth-a", model: "deepseek-v4.1-flash"}] = now.Add(-time.Second)
	s.freeQuotaMu.Unlock()
	if got, err := resolve(acctA, "auth-a", "deepseek-v4.1-flash"); err != nil || got != "deepseek-v4.1-flash" {
		t.Fatalf("recovered account: got %q err=%v", got, err)
	}
	if got, err := resolve(acctB, "auth-b", "deepseek-v4.1-flash"); got != "" || !errors.As(err, &detail) || detail.Code != "transient_rate_limit" {
		t.Fatalf("still exhausted peer after recovery: got %q err=%+v", got, err)
	}
}

func TestResolveSmartUpstreamModelVariantEdgeCases(t *testing.T) {
	s := New()
	defer s.Close()
	chosen, _ := selectSite("workbuddy-ai")
	now := time.Now()
	resetAt := now.Add(time.Hour).UTC().Truncate(time.Second)
	free := 0.0
	paid := 0.03
	freeTrue := true
	paidFalse := false
	freeOnly := freeFallbackCredential("auth-free", []CatalogModel{
		{ID: "deepseek-v4.1-flash", Name: "Deepseek-V4.1-Flash", CreditRate: &free, Free: &freeTrue},
	})
	paidOnly := freeFallbackCredential("auth-paid", []CatalogModel{
		{ID: "deepseek-v4.1-flash-paid", Name: "Deepseek-V4.1-Flash", CreditRate: &paid, Free: &paidFalse},
	})
	acctSet := map[string]freeGuardAccount{}
	for _, pair := range []struct {
		id     string
		stored credential
	}{{"auth-free", freeOnly}, {"auth-paid", paidOnly}} {
		acct, ok := newFreeGuardAccount(pair.id, "workbuddy-ai", pair.stored)
		if !ok {
			t.Fatalf("account %s snapshot rejected", pair.id)
		}
		acctSet[pair.id] = acct
	}
	s.replaceFreeGuardAccounts(acctSet)

	// A paid-only account (including -paid suffix variants) always routes to paid.
	if got, err := s.resolveSmartUpstreamModel(paidOnly, "auth-paid", chosen, "deepseek-v4.1-flash", nil); err != nil || got != "deepseek-v4.1-flash-paid" {
		t.Fatalf("paid-only account: got %q err=%v", got, err)
	}
	exhausted := &Error{
		Code: "transient_rate_limit", Message: "usage frequency limit",
		HTTPStatus: http.StatusTooManyRequests, UpstreamCode: "6004", modelResetAt: resetAt,
	}
	if !s.recordFreeQuotaCooldown("auth-free", "deepseek-v4.1-flash", exhausted) {
		t.Fatal("free quota cooldown was not recorded")
	}
	// The only free-capable account has no paid variant: report the cooldown.
	got, err := s.resolveSmartUpstreamModel(freeOnly, "auth-free", chosen, "deepseek-v4.1-flash", nil)
	var detail *Error
	if got != "" || !errors.As(err, &detail) || detail.Code != "transient_rate_limit" || detail.UpstreamCode != "6004" {
		t.Fatalf("free-only exhausted: got %q err=%+v", got, err)
	}
}
