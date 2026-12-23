package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	checkinStatusPath        = "/v2/billing/meter/checkin-activity-status"
	dailyCheckinPath         = "/v2/billing/meter/daily-checkin"
	resourceSummaryPath      = "/billing/meter/get-user-resource-summary"
	resourcePaidPackagesPath = "/billing/meter/get-user-resource-paid-packages"
	resourceFreePackagesPath = "/billing/meter/get-user-resource-free-packages"
	enterpriseUsagePath      = "/billing/meter/get-enterprise-user-usage"
)

var (
	paidPackageCodes = []string{
		"TCACA_code_002_AkiJS3ZHF5",
		"TCACA_code_005_maRGyrHhw1",
		"TCACA_code_003_FAnt7lcmRT",
		"TCACA_code_023_4xbGhMrE6q",
		"TCACA_code_026_BaESVICNoi",
		"TCACA_code_027_0FCGVA6vSa",
		"TCACA_code_043_6oIkxT7Z0S",
		"TCACA_code_009_0XmEQc2xOf",
		"TCACA_code_038_OhvqZtiPKr",
		"TCACA_code_036_lupO5WgNdG",
	}
	freePackageCodes = []string{
		"TCACA_code_001_PqouKr6QWV",
		"TCACA_code_008_cfWoLwvjU4",
		"TCACA_code_035_ArVxJcGDsm",
		"TCACA_code_006_DbXS0lrypC",
		"TCACA_code_039_KRcQj7wUat",
		"TCACA_code_040_mi9rCYg46x",
		"TCACA_code_007_nzdH5h4Nl0",
		"TCACA_code_028_NtpWi0jzXs",
		"TCACA_code_037_WxOD3MpI2o",
		"TCACA_code_029_6wCGEWquYy",
		"TCACA_code_030_BjSt89qTvr",
	}
	planPackageCodes = map[string]bool{
		"TCACA_code_002_AkiJS3ZHF5": true,
		"TCACA_code_005_maRGyrHhw1": true,
		"TCACA_code_003_FAnt7lcmRT": true,
		"TCACA_code_023_4xbGhMrE6q": true,
		"TCACA_code_026_BaESVICNoi": true,
		"TCACA_code_027_0FCGVA6vSa": true,
		"TCACA_code_043_6oIkxT7Z0S": true,
		"TCACA_code_035_ArVxJcGDsm": true,
		"TCACA_code_039_KRcQj7wUat": true,
		"TCACA_code_040_mi9rCYg46x": true,
	}
	extraPackageCodes = map[string]bool{
		"TCACA_code_028_NtpWi0jzXs": true,
		"TCACA_code_037_WxOD3MpI2o": true,
		"TCACA_code_009_0XmEQc2xOf": true,
		"TCACA_code_038_OhvqZtiPKr": true,
		"TCACA_code_036_lupO5WgNdG": true,
		"TCACA_code_007_nzdH5h4Nl0": true,
		"TCACA_code_029_6wCGEWquYy": true,
		"TCACA_code_030_BjSt89qTvr": true,
	}
	extraAIPackageCodes = map[string]bool{
		"TCACA_code_008_cfWoLwvjU4": true,
		"TCACA_code_006_DbXS0lrypC": true,
	}
	freeMonPackageCode = "TCACA_code_008_cfWoLwvjU4"
	dailyPackageCode   = "TCACA_code_001_PqouKr6QWV"
)

var beijingLocation = time.FixedZone("Asia/Shanghai", 8*3600)

// QuotaPackageInfo describes one active credit bucket or package.
type QuotaPackageInfo struct {
	Code        string  `json:"code"`
	Name        string  `json:"name,omitempty"`
	Category    string  `json:"category"` // plan | extra | enterprise | unknown
	Total       float64 `json:"total"`
	Used        float64 `json:"used"`
	Remaining   float64 `json:"remaining"`
	ExpiresAt   string  `json:"expires_at,omitempty"`
	CycleEndsAt string  `json:"cycle_ends_at,omitempty"`
	IsSlice     bool    `json:"is_slice,omitempty"`
}

// QuotaSnapshot captures normalized account quota and credit balances.
type QuotaSnapshot struct {
	Site        string             `json:"site"`
	Scope       string             `json:"scope"` // personal | enterprise
	PlanCode    string             `json:"plan_code,omitempty"`
	PlanName    string             `json:"plan_name,omitempty"`
	IsPaid      bool               `json:"is_paid"`
	PlanTotal   float64            `json:"plan_total"`
	PlanUsed    float64            `json:"plan_used"`
	PlanRemain  float64            `json:"plan_remain"`
	ExtraTotal  float64            `json:"extra_total"`
	ExtraUsed   float64            `json:"extra_used"`
	ExtraRemain float64            `json:"extra_remain"`
	Total       float64            `json:"total"`
	Used        float64            `json:"used"`
	Remaining   float64            `json:"remaining"`
	ResetsAt    string             `json:"resets_at,omitempty"`
	ExpiringAt  string             `json:"expiring_at,omitempty"`
	ExpiringAmt float64            `json:"expiring_amount,omitempty"`
	Packages    []QuotaPackageInfo `json:"packages,omitempty"`
	FetchedAt   time.Time          `json:"fetched_at"`
}

// DailyActionResult captures the result of a daily check-in probe or claim.
type DailyActionResult struct {
	AuthIndex   string    `json:"auth_index"`
	AuthID      string    `json:"auth_id"`
	Label       string    `json:"label,omitempty"`
	Site        string    `json:"site"`
	Kind        string    `json:"kind"`    // checkin
	Outcome     string    `json:"outcome"` // claimed | done | pending | inactive | ineligible | failed
	Credit      float64   `json:"credit,omitempty"`
	StreakDays  int       `json:"streak_days,omitempty"`
	Message     string    `json:"message,omitempty"`
	PerformedAt time.Time `json:"performed_at"`
}

// AccountBillingSnapshot caches the latest quota and daily action status for one credential.
type AccountBillingSnapshot struct {
	Quota       *QuotaSnapshot     `json:"quota,omitempty"`
	DailyStatus *DailyActionResult `json:"daily_status,omitempty"`
}

// QuotaDescribeResponse describes supported quota providers for CPA QuotaProvider RPC.
type QuotaDescribeResponse struct {
	SupportedProviders []string `json:"supported_providers,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportsReset      bool     `json:"supports_reset,omitempty"`
}

type QuotaFetchRequest struct {
	AuthIndex      string            `json:"auth_index"`
	AuthID         string            `json:"auth_id"`
	Provider       string            `json:"provider"`
	StorageJSON    []byte            `json:"storage_json,omitempty"`
	Metadata       map[string]any    `json:"metadata,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
	HostCallbackID string            `json:"host_callback_id,omitempty"`
}

type QuotaSubscription struct {
	Plan     string `json:"plan,omitempty"`
	TierName string `json:"tierName,omitempty"`
	TierID   string `json:"tierId,omitempty"`
}

type QuotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}

type QuotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []QuotaBucket `json:"buckets,omitempty"`
}

type QuotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type QuotaFetchResponse struct {
	Subscription       *QuotaSubscription `json:"subscription,omitempty"`
	Summary            []QuotaMetric      `json:"summary,omitempty"`
	ServerTimeOffsetMs int64              `json:"serverTimeOffsetMs,omitempty"`
	Groups             []QuotaGroup       `json:"groups,omitempty"`
}

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		val, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			return fmt.Errorf("invalid numeric string %q", s)
		}
		*f = flexFloat(val)
		return nil
	}
	val, err := strconv.ParseFloat(string(trimmed), 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Errorf("invalid numeric value %s", string(trimmed))
	}
	*f = flexFloat(val)
	return nil
}

type apiCallError struct {
	status       int
	code         int
	message      string
	invalidToken bool
	unreadable   bool
}

func (e *apiCallError) Error() string {
	if strings.TrimSpace(e.message) != "" {
		return e.message
	}
	return fmt.Sprintf("WorkBuddy API failed (status=%d code=%d)", e.status, e.code)
}

func (s *Service) accountLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acctLocks == nil {
		s.acctLocks = make(map[string]*sync.Mutex)
	}
	m := s.acctLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		s.acctLocks[key] = m
	}
	return m
}

func accountBillingKey(authID, authIndex string) string {
	if trimmed := strings.TrimSpace(authID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(authIndex)
}

func (s *Service) cacheQuota(key string, snap QuotaSnapshot) {
	if key == "" {
		return
	}
	s.billingMu.Lock()
	defer s.billingMu.Unlock()
	if s.billingCache == nil {
		s.billingCache = make(map[string]AccountBillingSnapshot)
	}
	cur := s.billingCache[key]
	snapCopy := snap
	cur.Quota = &snapCopy
	s.billingCache[key] = cur
}

func (s *Service) cacheDailyStatus(key string, res DailyActionResult) {
	if key == "" {
		return
	}
	s.billingMu.Lock()
	defer s.billingMu.Unlock()
	if s.billingCache == nil {
		s.billingCache = make(map[string]AccountBillingSnapshot)
	}
	cur := s.billingCache[key]
	resCopy := res
	cur.DailyStatus = &resCopy
	s.billingCache[key] = cur
}

func (s *Service) cachedBilling(key string) AccountBillingSnapshot {
	s.billingMu.RLock()
	defer s.billingMu.RUnlock()
	if s.billingCache == nil {
		return AccountBillingSnapshot{}
	}
	cur := s.billingCache[key]
	var out AccountBillingSnapshot
	if cur.Quota != nil {
		q := *cur.Quota
		out.Quota = &q
	}
	if cur.DailyStatus != nil {
		d := *cur.DailyStatus
		out.DailyStatus = &d
	}
	return out
}

func (s *Service) fetchQuotaRPC(ctx context.Context, raw []byte, call func(string, []byte) ([]byte, error)) (QuotaFetchResponse, error) {
	var req QuotaFetchRequest
	if err := decode(raw, &req); err != nil {
		return QuotaFetchResponse{}, err
	}
	if strings.TrimSpace(req.AuthIndex) == "" && len(bytes.TrimSpace(req.StorageJSON)) == 0 {
		return QuotaFetchResponse{}, failure("invalid_request", "auth_index or storage_json is required", 400)
	}
	call = s.bindHostCall(call)
	snap, err := s.FetchAccountQuota(ctx, req.HostCallbackID, call, req.AuthIndex, req.StorageJSON)
	if err != nil {
		return QuotaFetchResponse{}, err
	}
	return quotaSnapshotToRPC(snap), nil
}

// FetchAccountQuota queries WorkBuddy quota and package balances for a credential.
func (s *Service) FetchAccountQuota(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), authIndex string, inlineStorage []byte) (QuotaSnapshot, error) {
	rec, err := s.resolveAuthRecord(ctx, callbackID, call, authIndex, inlineStorage)
	if err != nil {
		return QuotaSnapshot{}, err
	}
	lockKey := rec.AuthIndex
	if lockKey == "" {
		lockKey = rec.Auth.ID
	}
	mu := s.accountLock(lockKey)
	mu.Lock()
	defer mu.Unlock()

	snap, nextRec, err := s.fetchQuotaWithRefresh(ctx, callbackID, call, rec)
	if err != nil {
		return QuotaSnapshot{}, err
	}
	s.cacheQuota(accountBillingKey(nextRec.Auth.ID, nextRec.AuthIndex), snap)
	return snap, nil
}

func (s *Service) fetchQuotaWithRefresh(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (QuotaSnapshot, hostAuthRecord, error) {
	snap, err := fetchQuotaForRecord(ctx, callbackID, call, rec, time.Now())
	if err != nil && isAPIUnauthorized(err) {
		if refreshed, rErr := s.refreshAndSaveRecord(ctx, callbackID, call, rec); rErr == nil {
			rec = refreshed
			snap, err = fetchQuotaForRecord(ctx, callbackID, call, rec, time.Now())
		}
	}
	if err != nil {
		return QuotaSnapshot{}, rec, toPublicError(err)
	}
	return snap, rec, nil
}

type summaryPackageDTO struct {
	PackageCode         string    `json:"PackageCode"`
	PackageName         string    `json:"PackageName"`
	CycleTotalCapacity  flexFloat `json:"CycleTotalCapacity"`
	CycleUsedCapacity   flexFloat `json:"CycleUsedCapacity"`
	CycleRemainCapacity flexFloat `json:"CycleRemainCapacity"`
}

type creditGroupDTO struct {
	Kind                string    `json:"Kind"`
	CycleTotalCapacity  flexFloat `json:"CycleTotalCapacity"`
	CycleUsedCapacity   flexFloat `json:"CycleUsedCapacity"`
	CycleRemainCapacity flexFloat `json:"CycleRemainCapacity"`
}

type resourceSummaryDTO struct {
	IsPaidUser              bool                `json:"IsPaidUser"`
	SubscriptionPackageCode string              `json:"SubscriptionPackageCode"`
	SubscriptionPackageName string              `json:"SubscriptionPackageName"`
	Packages                []summaryPackageDTO `json:"Packages"`
	CreditGroups            []creditGroupDTO    `json:"CreditGroups"`
}

type slicePeriodDetailDTO struct {
	SlicePeriodCapacitySizePrecise   flexFloat `json:"SlicePeriodCapacitySizePrecise"`
	SlicePeriodCapacityRemainPrecise flexFloat `json:"SlicePeriodCapacityRemainPrecise"`
}

type resourcePackageDTO struct {
	PackageCode              string                 `json:"PackageCode"`
	PackageName              string                 `json:"PackageName"`
	CapacityType             json.RawMessage        `json:"CapacityType"`
	DeductionEndTime         json.RawMessage        `json:"DeductionEndTime"`
	ExpiredTime              string                 `json:"ExpiredTime"`
	CycleStartTime           string                 `json:"CycleStartTime"`
	CycleEndTime             string                 `json:"CycleEndTime"`
	CycleCapacitySizePrecise flexFloat              `json:"CycleCapacitySizePrecise"`
	CycleCapacityRemain      flexFloat              `json:"CycleCapacityRemain"`
	CycleCapacityRemainPrec  flexFloat              `json:"CycleCapacityRemainPrecise"`
	SlicePeriodUsageDetails  []slicePeriodDetailDTO `json:"SlicePeriodUsageDetails"`
}

type enterpriseUsageDTO struct {
	LimitNum       flexFloat `json:"limitNum"`
	Credit         flexFloat `json:"credit"`
	CycleStartTime string    `json:"cycleStartTime"`
	CycleResetTime string    `json:"cycleResetTime"`
}

func fetchQuotaForRecord(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord, now time.Time) (QuotaSnapshot, error) {
	scope := "personal"
	if rec.Stored.EnterpriseID != "" {
		scope = "enterprise"
	}
	var summary resourceSummaryDTO
	if _, err := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, resourceSummaryPath, []byte("{}"), &summary); err != nil {
		return QuotaSnapshot{}, err
	}

	if scope == "enterprise" && len(summary.Packages) == 0 && len(summary.CreditGroups) == 0 {
		var ent enterpriseUsageDTO
		if _, err := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, enterpriseUsagePath, []byte("{}"), &ent); err != nil {
			return QuotaSnapshot{}, err
		}
		return buildEnterpriseQuotaSnapshot(rec, ent, now), nil
	}

	packages, pkgErr := fetchDetailPackages(ctx, rec, callbackID, call, now)
	if pkgErr != nil && isAPIUnauthorized(pkgErr) {
		return QuotaSnapshot{}, pkgErr
	}
	return buildPersonalQuotaSnapshot(rec, summary, packages, now), nil
}

func fetchDetailPackages(ctx context.Context, rec hostAuthRecord, callbackID string, call func(string, []byte) ([]byte, error), now time.Time) ([]resourcePackageDTO, error) {
	day := now.In(beijingLocation).Format("2006-01-02")
	queries := []struct {
		path string
		body func(page int) map[string]any
	}{
		{
			path: resourcePaidPackagesPath,
			body: func(page int) map[string]any {
				return map[string]any{
					"PackageCodes":  paidPackageCodes,
					"NeedRenewInfo": true,
					"PageNumber":    page,
					"PageSize":      200,
					"Status":        []int{0, 3},
				}
			},
		},
		{
			path: resourceFreePackagesPath,
			body: func(page int) map[string]any {
				return map[string]any{
					"PackageCodes":         freePackageCodes,
					"SlicePeriodStartTime": day + " 00:00:00",
					"SlicePeriodEndTime":   day + " 23:59:59",
					"PageNumber":           page,
					"PageSize":             200,
					"Status":               []int{0, 3},
				}
			},
		},
	}

	var out []resourcePackageDTO
	for _, q := range queries {
		for page := 1; page <= 10; page++ {
			payload, err := json.Marshal(q.body(page))
			if err != nil {
				return out, err
			}
			var pageResp struct {
				Accounts   []resourcePackageDTO `json:"Accounts"`
				TotalCount int                  `json:"TotalCount"`
			}
			if _, err := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, q.path, payload, &pageResp); err != nil {
				return out, err
			}
			out = append(out, pageResp.Accounts...)
			if len(pageResp.Accounts) < 200 || (pageResp.TotalCount > 0 && len(out) >= pageResp.TotalCount) {
				break
			}
		}
	}
	return out, nil
}

func buildEnterpriseQuotaSnapshot(rec hostAuthRecord, ent enterpriseUsageDTO, now time.Time) QuotaSnapshot {
	total := float64(ent.LimitNum)
	used := float64(ent.Credit)
	remain := math.Max(0, total-used)
	var resetsAt string
	if t, ok := parseBeijingTime(ent.CycleResetTime); ok {
		resetsAt = t.UTC().Format(time.RFC3339)
	}
	snap := QuotaSnapshot{
		Site:       rec.Site.id,
		Scope:      "enterprise",
		PlanName:   "Enterprise",
		IsPaid:     true,
		PlanTotal:  total,
		PlanUsed:   used,
		PlanRemain: remain,
		Total:      total,
		Used:       used,
		Remaining:  remain,
		ResetsAt:   resetsAt,
		FetchedAt:  now.UTC(),
	}
	if total > 0 {
		snap.Packages = []QuotaPackageInfo{{
			Code:        "enterprise",
			Name:        "Enterprise Credits",
			Category:    "enterprise",
			Total:       total,
			Used:        used,
			Remaining:   remain,
			CycleEndsAt: resetsAt,
		}}
	}
	return snap
}

func buildPersonalQuotaSnapshot(rec hostAuthRecord, sum resourceSummaryDTO, packages []resourcePackageDTO, now time.Time) QuotaSnapshot {
	isIntl := rec.Site.id == "workbuddy-ai"
	isPlanCode := func(code string) bool {
		if code == "" {
			return false
		}
		if code == sum.SubscriptionPackageCode || planPackageCodes[code] {
			return true
		}
		return !isIntl && code == freeMonPackageCode
	}
	isExtraCode := func(code string) bool {
		if extraPackageCodes[code] || code == dailyPackageCode {
			return true
		}
		return isIntl && extraAIPackageCodes[code]
	}

	var planTotal, planUsed, extraTotal, extraUsed float64
	hasGroups := false
	hasPlanGroup := false
	hasExtraGroup := false
	for _, g := range sum.CreditGroups {
		if g.CycleTotalCapacity <= 0 && g.CycleUsedCapacity <= 0 && g.CycleRemainCapacity <= 0 {
			continue
		}
		hasGroups = true
		if g.Kind == "plan_base" {
			hasPlanGroup = true
			planTotal += float64(g.CycleTotalCapacity)
			planUsed += float64(g.CycleUsedCapacity)
		} else {
			hasExtraGroup = true
			extraTotal += float64(g.CycleTotalCapacity)
			extraUsed += float64(g.CycleUsedCapacity)
		}
	}

	summedCodes := make(map[string]bool, len(sum.Packages))
	var prepaidRemain float64
	for _, p := range sum.Packages {
		if p.CycleTotalCapacity > 0 {
			isPlan := isPlanCode(p.PackageCode)
			if isPlan && (!hasGroups || !hasPlanGroup) {
				planTotal += float64(p.CycleTotalCapacity)
				planUsed += float64(p.CycleUsedCapacity)
				if p.PackageCode != "" {
					summedCodes[p.PackageCode] = true
				}
			} else if !isPlan && (!hasGroups || !hasExtraGroup) {
				extraTotal += float64(p.CycleTotalCapacity)
				extraUsed += float64(p.CycleUsedCapacity)
				if p.PackageCode != "" {
					summedCodes[p.PackageCode] = true
				}
			} else if p.PackageCode != "" && hasGroups {
				summedCodes[p.PackageCode] = true
			}
		} else if p.CycleRemainCapacity > 0 {
			prepaidRemain += float64(p.CycleRemainCapacity)
		}
	}

	var packageInfos []QuotaPackageInfo
	var soonestExpiry time.Time
	var expiringAmt float64
	var resetsAt string

	for _, p := range packages {
		isSlice := strings.Trim(string(bytes.TrimSpace(p.CapacityType)), `"`) == "4"
		endTime := packageEndTime(p)
		if !endTime.IsZero() && !endTime.After(now) {
			continue
		}

		var pTotal, pRemain float64
		if isSlice && len(p.SlicePeriodUsageDetails) > 0 {
			pTotal = float64(p.SlicePeriodUsageDetails[0].SlicePeriodCapacitySizePrecise)
			pRemain = math.Min(pTotal, float64(p.SlicePeriodUsageDetails[0].SlicePeriodCapacityRemainPrecise))
		} else {
			pTotal = float64(p.CycleCapacitySizePrecise)
			if p.CycleCapacityRemainPrec > 0 {
				pRemain = float64(p.CycleCapacityRemainPrec)
			} else {
				pRemain = float64(p.CycleCapacityRemain)
			}
			if pTotal > 0 {
				pRemain = math.Min(pTotal, pRemain)
			}
		}

		if isExtraCode(p.PackageCode) && !summedCodes[p.PackageCode] && pTotal > 0 {
			extraTotal += pTotal
			extraUsed += math.Max(0, pTotal-pRemain)
		}

		if pRemain > 0 && !endTime.IsZero() && !isSlice && p.PackageCode != dailyPackageCode && (summedCodes[p.PackageCode] || isExtraCode(p.PackageCode)) {
			if soonestExpiry.IsZero() || endTime.Before(soonestExpiry) {
				soonestExpiry = endTime
				expiringAmt = pRemain
			} else if endTime.Equal(soonestExpiry) {
				expiringAmt += pRemain
			}
		}

		if sum.SubscriptionPackageCode != "" && p.PackageCode == sum.SubscriptionPackageCode {
			if cycleEnd, ok := parseBeijingTime(p.CycleEndTime); ok && cycleEnd.After(now) {
				resetsAt = cycleEnd.UTC().Format(time.RFC3339)
			}
		} else if sum.SubscriptionPackageCode == "" && resetsAt == "" && isSlice {
			if cycleEnd, ok := parseBeijingTime(p.CycleEndTime); ok && cycleEnd.After(now) {
				resetsAt = cycleEnd.UTC().Format(time.RFC3339)
			}
		}

		if pTotal > 0 || pRemain > 0 {
			cat := "unknown"
			switch {
			case isPlanCode(p.PackageCode):
				cat = "plan"
			case isExtraCode(p.PackageCode):
				cat = "extra"
			}
			info := QuotaPackageInfo{
				Code:      p.PackageCode,
				Name:      p.PackageName,
				Category:  cat,
				Total:     pTotal,
				Used:      math.Max(0, pTotal-pRemain),
				Remaining: pRemain,
				IsSlice:   isSlice,
			}
			if !endTime.IsZero() {
				info.ExpiresAt = endTime.UTC().Format(time.RFC3339)
			}
			if cycleEnd, ok := parseBeijingTime(p.CycleEndTime); ok {
				info.CycleEndsAt = cycleEnd.UTC().Format(time.RFC3339)
			}
			packageInfos = append(packageInfos, info)
		}
	}

	if prepaidRemain > 0 {
		extraTotal += prepaidRemain
	}

	planRemain := math.Max(0, planTotal-planUsed)
	extraRemain := math.Max(0, extraTotal-extraUsed)
	total := planTotal + extraTotal
	used := planUsed + extraUsed
	remain := math.Max(0, total-used)

	planName := strings.TrimSpace(sum.SubscriptionPackageName)
	if planName == "" {
		if sum.IsPaidUser {
			planName = "Paid"
		} else {
			planName = "Free"
		}
	}
	var expiringAt string
	if !soonestExpiry.IsZero() {
		expiringAt = soonestExpiry.UTC().Format(time.RFC3339)
	}

	return QuotaSnapshot{
		Site:        rec.Site.id,
		Scope:       "personal",
		PlanCode:    sum.SubscriptionPackageCode,
		PlanName:    planName,
		IsPaid:      sum.IsPaidUser,
		PlanTotal:   planTotal,
		PlanUsed:    planUsed,
		PlanRemain:  planRemain,
		ExtraTotal:  extraTotal,
		ExtraUsed:   extraUsed,
		ExtraRemain: extraRemain,
		Total:       total,
		Used:        used,
		Remaining:   remain,
		ResetsAt:    resetsAt,
		ExpiringAt:  expiringAt,
		ExpiringAmt: expiringAmt,
		Packages:    packageInfos,
		FetchedAt:   now.UTC(),
	}
}

func quotaSnapshotToRPC(snap QuotaSnapshot) QuotaFetchResponse {
	tierName := "Free"
	if snap.IsPaid {
		tierName = "Pro"
	}
	if snap.Scope == "enterprise" {
		tierName = "Enterprise"
	}
	resp := QuotaFetchResponse{
		Subscription: &QuotaSubscription{
			Plan:     snap.PlanName,
			TierName: tierName,
			TierID:   snap.PlanCode,
		},
		Summary: []QuotaMetric{
			{Key: "remaining_credits", Label: "Remaining Credits", Value: snap.Remaining, Unit: "credits", Format: "number"},
			{Key: "total_credits", Label: "Total Credits", Value: snap.Total, Unit: "credits", Format: "number"},
			{Key: "used_credits", Label: "Used Credits", Value: snap.Used, Unit: "credits", Format: "number"},
			{Key: "extra_remaining_credits", Label: "Bonus & Check-in Credits", Value: snap.ExtraRemain, Unit: "credits", Format: "number"},
		},
	}

	var buckets []QuotaBucket
	if snap.PlanTotal > 0 {
		buckets = append(buckets, QuotaBucket{
			Window:            "标准额度",
			RemainingFraction: clampFraction(snap.PlanRemain / snap.PlanTotal),
			ResetTime:         snap.ResetsAt,
			Description:       fmt.Sprintf("标准 %.2f / %.2f", snap.PlanRemain, snap.PlanTotal),
		})
	}
	if snap.ExtraTotal > 0 {
		buckets = append(buckets, QuotaBucket{
			Window:            "额外额度",
			RemainingFraction: clampFraction(snap.ExtraRemain / snap.ExtraTotal),
			ResetTime:         snap.ExpiringAt,
			Description:       fmt.Sprintf("额外 %.2f / %.2f", snap.ExtraRemain, snap.ExtraTotal),
		})
	}
	if len(buckets) > 0 {
		resp.Groups = []QuotaGroup{{DisplayName: "WorkBuddy Credits", Buckets: buckets}}
	}
	return resp
}

func clampFraction(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ProbeAccountDailyStatus inspects today's check-in status without mutating.
func (s *Service) ProbeAccountDailyStatus(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (DailyActionResult, hostAuthRecord, error) {
	res, nextRec, err := s.probeCheckin(ctx, callbackID, call, rec)
	if err == nil {
		s.cacheDailyStatus(accountBillingKey(nextRec.Auth.ID, nextRec.AuthIndex), res)
	}
	return res, nextRec, err
}

// RunAccountCheckin executes daily check-in for a domestic or international WorkBuddy credential.
func (s *Service) RunAccountCheckin(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), authIndex string) (DailyActionResult, error) {
	rec, err := s.resolveAuthRecord(ctx, callbackID, call, authIndex, nil)
	if err != nil {
		return DailyActionResult{}, err
	}
	return s.runAccountCheckinRecord(ctx, callbackID, call, rec), nil
}

func (s *Service) runAccountCheckinRecord(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) DailyActionResult {
	mu := s.accountLock(rec.AuthIndex)
	mu.Lock()
	defer mu.Unlock()

	res, nextRec := s.executeCheckin(ctx, callbackID, call, rec)
	s.cacheDailyStatus(accountBillingKey(nextRec.Auth.ID, nextRec.AuthIndex), res)
	if res.Outcome == "claimed" || res.Outcome == "done" {
		if snap, _, qErr := s.fetchQuotaWithRefresh(ctx, callbackID, call, nextRec); qErr == nil {
			s.cacheQuota(accountBillingKey(nextRec.Auth.ID, nextRec.AuthIndex), snap)
		}
	}
	return res
}

type checkinStatusDTO struct {
	Active           bool      `json:"active"`
	TodayCheckedIn   bool      `json:"today_checked_in"`
	TodayCheckedInCC bool      `json:"todayCheckedIn"`
	TodayCredit      flexFloat `json:"today_credit"`
	DailyCredit      flexFloat `json:"daily_credit"`
	StreakDays       int       `json:"streak_days"`
}

type checkinResultDTO struct {
	Credit     flexFloat `json:"credit"`
	StreakDays int       `json:"streak_days"`
	Message    string    `json:"message"`
}

func (s *Service) probeCheckin(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (DailyActionResult, hostAuthRecord, error) {
	now := time.Now().UTC()
	res := DailyActionResult{
		AuthIndex:   rec.AuthIndex,
		AuthID:      rec.Auth.ID,
		Label:       rec.Auth.Label,
		Site:        rec.Site.id,
		Kind:        "checkin",
		PerformedAt: now,
	}
	var st checkinStatusDTO
	_, err := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, checkinStatusPath, []byte("{}"), &st)
	if err != nil && isAPIUnauthorized(err) {
		if refreshed, rErr := s.refreshAndSaveRecord(ctx, callbackID, call, rec); rErr == nil {
			rec = refreshed
			_, err = callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, checkinStatusPath, []byte("{}"), &st)
		}
	}
	if err != nil {
		if apiErr, ok := err.(*apiCallError); ok && (apiErr.code == 1001 || apiErr.code == 10001) {
			res.Outcome = "done"
			res.Message = "今日已签到"
			return res, rec, nil
		}
		return res, rec, err
	}
	if !st.Active {
		res.Outcome = "inactive"
		res.Message = "当前签到活动未开启"
		return res, rec, nil
	}
	checked := st.TodayCheckedIn || st.TodayCheckedInCC
	credit := float64(st.TodayCredit)
	if credit <= 0 {
		credit = float64(st.DailyCredit)
	}
	res.Credit = credit
	res.StreakDays = st.StreakDays
	if checked {
		res.Outcome = "done"
		res.Message = "今日已签到"
	} else {
		res.Outcome = "pending"
		res.Message = "今日待签到"
	}
	return res, rec, nil
}

func (s *Service) executeCheckin(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), rec hostAuthRecord) (DailyActionResult, hostAuthRecord) {
	res, rec, err := s.probeCheckin(ctx, callbackID, call, rec)
	if err != nil {
		res.Outcome = "failed"
		res.Message = err.Error()
		res.PerformedAt = time.Now().UTC()
		return res, rec
	}
	if res.Outcome == "done" || res.Outcome == "inactive" {
		return res, rec
	}

	const maxAttempts = 3
	for attempt := range maxAttempts {
		var got checkinResultDTO
		_, err := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, dailyCheckinPath, []byte("{}"), &got)
		if err == nil {
			res.Outcome = "claimed"
			res.Credit = float64(got.Credit)
			res.StreakDays = got.StreakDays
			if strings.TrimSpace(got.Message) != "" {
				res.Message = got.Message
			} else if res.Credit > 0 {
				res.Message = fmt.Sprintf("签到成功，获得 %.0f 积分", res.Credit)
			} else {
				res.Message = "签到成功"
			}
			res.PerformedAt = time.Now().UTC()
			return res, rec
		}

		apiErr, ok := err.(*apiCallError)
		if !ok {
			res.Outcome = "failed"
			res.Message = err.Error()
			res.PerformedAt = time.Now().UTC()
			return res, rec
		}

		switch apiErr.code {
		case 1001, 10001:
			res.Outcome = "done"
			res.Message = "今日已签到"
			res.PerformedAt = time.Now().UTC()
			return res, rec
		case 1002:
			res.Outcome = "ineligible"
			res.Message = nonEmptyOr(apiErr.message, "当前账号暂不具备签到资格")
			res.PerformedAt = time.Now().UTC()
			return res, rec
		case 1003:
			res.Outcome = "inactive"
			res.Message = nonEmptyOr(apiErr.message, "当前签到活动未开启")
			res.PerformedAt = time.Now().UTC()
			return res, rec
		}

		if apiErr.status == http.StatusUnauthorized || apiErr.invalidToken {
			var probe resourceSummaryDTO
			if _, probeErr := callWorkBuddyAPI(ctx, rec, callbackID, call, http.MethodPost, resourceSummaryPath, []byte("{}"), &probe); probeErr == nil {
				res.Outcome = "ineligible"
				res.Message = "账号凭证有效，但该账号签到受限于官方客户端环境"
				res.PerformedAt = time.Now().UTC()
				return res, rec
			}
			if refreshed, rErr := s.refreshAndSaveRecord(ctx, callbackID, call, rec); rErr == nil {
				rec = refreshed
				continue
			}
			res.Outcome = "failed"
			res.Message = "凭证已失效，请重新登录"
			res.PerformedAt = time.Now().UTC()
			return res, rec
		}

		transient := apiErr.status >= 500 || apiErr.code == 10000
		if transient && attempt+1 < maxAttempts {
			if sleepCtx(ctx, 250*time.Millisecond) != nil {
				res.Outcome = "failed"
				res.Message = "签到请求已取消"
				res.PerformedAt = time.Now().UTC()
				return res, rec
			}
			continue
		}

		res.Outcome = "failed"
		res.Message = apiErr.Error()
		res.PerformedAt = time.Now().UTC()
		return res, rec
	}

	res.Outcome = "failed"
	res.Message = "签到重试次数已耗尽"
	res.PerformedAt = time.Now().UTC()
	return res, rec
}

// RunAllDailyActions executes daily check-in across enabled WorkBuddy credentials.
// siteFilter limits execution to one site ("workbuddy" or "workbuddy-ai"); empty means all.
func (s *Service) RunAllDailyActions(ctx context.Context, callbackID string, call func(string, []byte) ([]byte, error), siteFilter string) ([]DailyActionResult, error) {
	if siteFilter != "" {
		if _, ok := selectSite(siteFilter); !ok {
			return nil, failure("invalid_request", "site must be workbuddy or workbuddy-ai", 400)
		}
	}
	call = s.bindHostCall(call)
	entries, err := hostAuthList(call)
	if err != nil {
		return nil, err
	}
	results := make([]DailyActionResult, 0, len(entries))
	for _, entry := range entries {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}
		if entry.Disabled || entry.AuthIndex == "" {
			continue
		}
		rec, err := hostAuthGet(call, entry.AuthIndex)
		if err != nil {
			if siteFilter == "" {
				results = append(results, dailyActionLoadFailure(entry, err))
			}
			continue
		}
		if siteFilter != "" && rec.Site.id != siteFilter {
			continue
		}
		rec, err = s.ensureFreshCredential(ctx, callbackID, call, rec)
		if err != nil {
			results = append(results, dailyActionLoadFailure(entry, err))
			continue
		}
		results = append(results, s.runAccountCheckinRecord(ctx, callbackID, call, rec))
	}
	return results, nil
}

func dailyActionLoadFailure(entry hostAuthEntry, err error) DailyActionResult {
	return DailyActionResult{
		AuthIndex:   entry.AuthIndex,
		AuthID:      entry.ID,
		Label:       entry.Label,
		Outcome:     "failed",
		Message:     err.Error(),
		PerformedAt: time.Now().UTC(),
	}
}

type scheduledSubmissionKey struct{}

type scheduledSubmission struct {
	before    func() error
	startedAt time.Time
	uncertain bool
}

func dailySubmissionRejected(path string, err error) bool {
	apiErr, ok := err.(*apiCallError)
	if !ok || apiErr.unreadable {
		return false
	}
	if apiErr.invalidToken || apiErr.status == http.StatusUnauthorized {
		return true
	}
	if path != dailyCheckinPath || apiErr.status >= 500 {
		return false
	}
	switch apiErr.code {
	case 1001, 10001, 1002, 1003:
		return true
	}
	return false
}

func applySiteAPIHeaders(headers map[string][]string, siteID, path string) {
	if siteID != "workbuddy-ai" {
		return
	}
	switch path {
	case checkinStatusPath, dailyCheckinPath:
		headers["User-Agent"] = []string{workbuddyAICheckinUserAgent()}
	case resourceSummaryPath, resourcePaidPackagesPath, resourceFreePackagesPath:
		headers["Accept-Language"] = []string{"en"}
	}
}

func callWorkBuddyAPI(ctx context.Context, rec hostAuthRecord, callbackID string, call func(string, []byte) ([]byte, error), method, path string, body []byte, target any) (_ json.RawMessage, resultErr error) {
	if ctx.Err() != nil {
		return nil, failure("request_cancelled", "WorkBuddy request was cancelled", 408)
	}
	if call == nil {
		return nil, failure("host_unavailable", "host HTTP callback is unavailable", 503)
	}
	headers, err := rec.Auth.RequestHeaders()
	if err != nil {
		return nil, err
	}
	headers["Accept"] = []string{"application/json"}
	if method != http.MethodGet {
		headers["Content-Type"] = []string{"application/json"}
	}
	applySiteAPIHeaders(headers, rec.Site.id, path)
	rawReq, err := json.Marshal(hostRequest{
		Method:         method,
		URL:            rec.Site.endpoint + path,
		Headers:        headers,
		Body:           body,
		HostCallbackID: callbackID,
	})
	if err != nil {
		return nil, failure("internal_error", "cannot encode host HTTP request", 500)
	}
	var submit *scheduledSubmission
	if path == dailyCheckinPath {
		submit, _ = ctx.Value(scheduledSubmissionKey{}).(*scheduledSubmission)
	}
	if submit != nil {
		if err := submit.before(); err != nil {
			return nil, err
		}
		submit.startedAt = time.Now()
		defer func() {
			if resultErr != nil && !dailySubmissionRejected(path, resultErr) {
				submit.uncertain = true
				// Do not expose this as a retryable API error to the existing
				// daily action flow. The host may have sent the mutation.
				resultErr = fmt.Errorf("scheduled daily submission outcome unknown: %w", resultErr)
			}
		}()
	}
	reply, err := call("host.http.do", rawReq)
	// Cancellation stops future requests, but must not erase an explicit
	// response to a scheduled mutation the host already sent.
	if submit == nil && ctx.Err() != nil {
		return nil, failure("request_cancelled", "WorkBuddy request was cancelled", 408)
	}
	if err != nil {
		return nil, failure("host_http_failed", "host HTTP request failed", 502)
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			StatusCode int
			Headers    map[string][]string
			Body       []byte
		} `json:"result"`
	}
	if json.Unmarshal(reply, &envelope) != nil || !envelope.OK || envelope.Result.StatusCode < 100 || envelope.Result.StatusCode > 599 {
		return nil, failure("host_http_failed", "host returned an invalid HTTP response", 502)
	}

	status := envelope.Result.StatusCode
	rawBody := bytes.TrimSpace(envelope.Result.Body)
	authReason := authenticationReason(status, envelope.Result.Headers, rawBody)
	if status == http.StatusUnauthorized || authReason != "" {
		return nil, &apiCallError{
			status:       status,
			invalidToken: authReason == "invalid_token" || status == http.StatusUnauthorized,
			message:      fmt.Sprintf("authentication rejected (%d)", status),
		}
	}
	if status >= 500 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests {
		return nil, &apiCallError{status: status, message: fmt.Sprintf("WorkBuddy upstream HTTP %d", status)}
	}
	if len(rawBody) == 0 {
		if status < 200 || status >= 300 {
			return nil, &apiCallError{status: status, message: fmt.Sprintf("WorkBuddy upstream HTTP %d", status)}
		}
		return nil, nil
	}

	var wrapped struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(rawBody, &wrapped) != nil {
		if status < 200 || status >= 300 {
			return nil, &apiCallError{status: status, unreadable: true, message: fmt.Sprintf("WorkBuddy upstream HTTP %d", status)}
		}
		return nil, &apiCallError{status: status, unreadable: true, message: "WorkBuddy returned non-JSON response"}
	}

	code := 0
	if len(wrapped.Code) != 0 && string(wrapped.Code) != "null" {
		val := strings.Trim(string(wrapped.Code), `"`)
		parsed, err := strconv.Atoi(val)
		if err != nil {
			return nil, &apiCallError{status: status, unreadable: true, message: "WorkBuddy returned non-numeric response code"}
		}
		code = parsed
	}
	msg := strings.TrimSpace(wrapped.Message)
	if msg == "" {
		msg = strings.TrimSpace(wrapped.Msg)
	}
	if status < 200 || status >= 300 || code != 0 {
		return nil, &apiCallError{status: status, code: code, message: msg}
	}

	payload := rawBody
	trimmedData := bytes.TrimSpace(wrapped.Data)
	if len(trimmedData) > 0 && !bytes.Equal(trimmedData, []byte("null")) {
		payload = trimmedData
	}
	if target != nil && len(payload) > 0 {
		if err := json.Unmarshal(payload, target); err != nil {
			return nil, &apiCallError{status: status, unreadable: true, message: fmt.Sprintf("decode WorkBuddy payload: %v", err)}
		}
	}
	return payload, nil
}

func isAPIUnauthorized(err error) bool {
	apiErr, ok := err.(*apiCallError)
	return ok && (apiErr.status == http.StatusUnauthorized || apiErr.invalidToken)
}

func toPublicError(err error) error {
	if e, ok := err.(*Error); ok {
		return e
	}
	if apiErr, ok := err.(*apiCallError); ok {
		status := apiErr.status
		if status == 0 || (status >= 200 && status < 300) {
			status = 502
		}
		return failure("upstream_error", apiErr.Error(), status)
	}
	return failure("upstream_error", err.Error(), 502)
}

func parseBeijingTime(value string) (time.Time, bool) {
	v := strings.TrimSpace(value)
	if v == "" {
		return time.Time{}, false
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", v, beijingLocation); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func packageEndTime(p resourcePackageDTO) time.Time {
	rawMs := strings.Trim(strings.TrimSpace(string(p.DeductionEndTime)), `"`)
	if rawMs != "" && rawMs != "null" {
		if ms, err := strconv.ParseInt(rawMs, 10, 64); err == nil && ms > 0 {
			return time.UnixMilli(ms)
		}
	}
	for _, candidate := range []string{p.ExpiredTime, p.CycleEndTime} {
		if t, ok := parseBeijingTime(candidate); ok {
			return t
		}
	}
	return time.Time{}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nonEmptyOr(val, fallback string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return fallback
}
