package workbuddy

import "testing"

func TestMapAccountEffortSnapsToAdvertisedLevels(t *testing.T) {
	deepseek := &CatalogModel{Efforts: []string{"none", "low", "high", "max"}, DefaultEffort: "high"}
	locked := &CatalogModel{Efforts: []string{"high"}}
	noDefault := &CatalogModel{Efforts: []string{"none", "max"}}
	cases := []struct {
		name    string
		model   *CatalogModel
		request string
		want    string
		ok      bool
	}{
		{"advertised", deepseek, "high", "high", true},
		{"minimal", deepseek, "minimal", "low", true},
		{"medium", deepseek, "medium", "high", true},
		{"xhigh", deepseek, "xhigh", "max", true},
		{"auto", deepseek, "auto", "high", true},
		{"adaptive", deepseek, "adaptive", "high", true},
		{"none stays", deepseek, "none", "none", true},
		{"unknown", deepseek, "ultra", "", false},
		{"locked none", locked, "none", "", false},
		{"locked max", locked, "max", "high", true},
		{"fallback highest", noDefault, "auto", "max", true},
		{"empty catalog", &CatalogModel{}, "high", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mapAccountEffort(tc.request, tc.model)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("mapAccountEffort(%q)=%q,%v want %q,%v", tc.request, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestBudgetToEffortBands(t *testing.T) {
	if budgetToEffort(4095) != "low" || budgetToEffort(4096) != "high" || budgetToEffort(16383) != "high" || budgetToEffort(16384) != "max" {
		t.Fatal("budget bands drifted")
	}
}
