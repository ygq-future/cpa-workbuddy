package workbuddy_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

func TestAutomaticDailyActionsSpreadAcrossAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := workbuddy.New()
		defer s.Close()
		start := schedulerTestMidnight()
		h := newFakeHostHarness(t, []workbuddy.AuthData{
			parsedIdentity(t, "workbuddy", ""), parsedIdentity(t, "workbuddy", "cn-team"),
			parsedIdentity(t, "workbuddy-ai", ""), parsedIdentity(t, "workbuddy", "disabled"),
		})
		h.files[3]["disabled"] = true
		var probes []time.Time
		var checkins int
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/checkin-activity-status"):
				probes = append(probes, time.Now())
				return 200, []byte(`{"code":0,"data":{"active":true,"today_checked_in":false}}`)
			case strings.HasSuffix(reqURL, "/daily-checkin"):
				checkins++
				return 200, []byte(`{"code":0,"data":{"credit":100}}`)
			default:
				return 404, []byte(`{}`)
			}
		}
		s.EnsureScheduler(h.call)
		time.Sleep(12*time.Hour + time.Second)
		synctest.Wait()
		if len(probes) != 3 || checkins != 3 {
			t.Fatalf("got %d probes, %d submissions; want 3, 3", len(probes), checkins)
		}
		if probes[0].Before(start.Add(6*time.Hour)) || probes[2].After(start.Add(12*time.Hour)) {
			t.Errorf("probes outside [06:00, 12:00]: %v", probes)
		}
		for i := 1; i < len(probes); i++ {
			if gap := probes[i].Sub(probes[i-1]); gap < time.Hour {
				t.Errorf("accounts ran only %v apart: %v", gap, probes)
			}
		}
		st := s.SchedulerSnapshot()
		if st.Running || st.LastRunAt == nil || !strings.Contains(st.LastRunSummary, "新签到 3") ||
			!strings.Contains(st.LastRunSummary, "共 3 个账号") {
			t.Errorf("missing daily run summary: %+v", st)
		}
	})
}

func TestAutomaticDailyActionsCheckStatusAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		schedulerTestMidnight()
		h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, "workbuddy", "")})
		var probes, submissions int
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/checkin-activity-status"):
				probes++
				if submissions != 0 {
					return 200, []byte(`{"code":0,"data":{"active":true,"today_checked_in":true}}`)
				}
				return 200, []byte(`{"code":0,"data":{"active":true}}`)
			case strings.HasSuffix(reqURL, "/daily-checkin"):
				submissions++
				return 200, []byte(`{"code":0,"data":{"credit":100}}`)
			default:
				return 404, []byte(`{}`)
			}
		}
		s := workbuddy.New()
		res, err := s.RunAccountCheckin(context.Background(), "manual", h.call, "workbuddy-a")
		s.Close()
		if err != nil || res.Outcome != "claimed" {
			t.Fatalf("manual check-in: %+v, %v", res, err)
		}
		s = workbuddy.New()
		defer s.Close()
		s.EnsureScheduler(h.call)
		time.Sleep(12*time.Hour + time.Second)
		synctest.Wait()
		if probes != 2 || submissions != 1 {
			t.Errorf("manual then scheduled: got %d probes and %d submissions; want 2, 1", probes, submissions)
		}
	})
}

func TestAutomaticDailyActionsDeduplicateAliasesAndRollOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		schedulerTestMidnight()
		s := workbuddy.New()
		defer s.Close()
		auth := parsedIdentity(t, "workbuddy", "")
		h := newFakeHostHarness(t, []workbuddy.AuthData{auth, auth})
		// Host IDs and indexes may differ even when stored identity is equal.
		h.files[1]["id"] = "another-host-id"
		var probes, submissions atomic.Int64
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			switch {
			case strings.HasSuffix(reqURL, "/checkin-activity-status"):
				probes.Add(1)
				return 200, []byte(`{"code":0,"data":{"active":true}}`)
			case strings.HasSuffix(reqURL, "/daily-checkin"):
				submissions.Add(1)
				return 200, []byte(`{"code":0,"data":{"credit":100}}`)
			default:
				return 404, []byte(`{}`)
			}
		}
		s.EnsureScheduler(h.call)
		time.Sleep(9 * time.Hour)
		synctest.Wait()
		if probes, submissions := probes.Load(), submissions.Load(); probes != 1 || submissions != 1 {
			t.Fatalf("first slot: got %d checks and %d submissions; want 1, 1", probes, submissions)
		}
		cfg := s.Config()
		cfg.AutoCheckinEnabled = false
		if err := s.UpdateConfig(cfg); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if st := s.SchedulerSnapshot(); st.Enabled || st.NextRunAt != nil {
			t.Errorf("paused schedule retained pending slot: %+v", st)
		}
		cfg.AutoCheckinEnabled = true
		cfg.AutoCheckinTime = "10:00"
		if err := s.UpdateConfig(cfg); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4*time.Hour + time.Second)
		synctest.Wait()
		if probes, submissions := probes.Load(), submissions.Load(); probes != 1 || submissions != 1 {
			t.Fatalf("rescheduled same day: got %d checks and %d submissions; want 1, 1", probes, submissions)
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if probes, submissions := probes.Load(), submissions.Load(); probes != 2 || submissions != 2 {
			t.Errorf("following day: got %d checks and %d submissions; want 2, 2", probes, submissions)
		}
	})
}

func TestAutomaticDailyActionsRespectAccountsDisabledAfterPlanning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		schedulerTestMidnight()
		s := workbuddy.New()
		defer s.Close()
		h := newFakeHostHarness(t, []workbuddy.AuthData{
			parsedIdentity(t, "workbuddy", ""), parsedIdentity(t, "workbuddy", "team"),
		})
		probes := 0
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			if strings.HasSuffix(reqURL, "/checkin-activity-status") {
				probes++
				return 200, []byte(`{"code":0,"data":{"active":false}}`)
			}
			return 404, []byte(`{}`)
		}
		s.EnsureScheduler(h.call)
		time.Sleep(6 * time.Hour)
		synctest.Wait()
		h.mu.Lock()
		for _, entry := range h.files {
			entry["disabled"] = true
		}
		h.mu.Unlock()
		time.Sleep(6*time.Hour + time.Second)
		synctest.Wait()
		if probes != 0 {
			t.Errorf("got %d requests after disabling planned accounts; want none", probes)
		}
	})
}

func TestAutomaticDailyActionsRecordLastRunBeforeWindowEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := schedulerTestMidnight()
		s := workbuddy.New()
		defer s.Close()
		h := newFakeHostHarness(t, []workbuddy.AuthData{
			parsedIdentity(t, "workbuddy", ""), parsedIdentity(t, "workbuddy", "team"),
		})
		var probes, submissions int
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			return schedulerCheckinResponse(reqURL, &probes, &submissions, false)
		}
		s.EnsureScheduler(h.call)
		time.Sleep(6*time.Hour + time.Second)
		synctest.Wait()
		st := s.SchedulerSnapshot()
		if st.NextRunAt == nil {
			t.Fatal("scheduler did not plan a slot")
		}
		time.Sleep(time.Until(*st.NextRunAt) + time.Second)
		synctest.Wait()
		if submissions != 1 {
			t.Fatalf("got %d submissions after first slot; want 1", submissions)
		}
		if !time.Now().Before(start.Add(12 * time.Hour)) {
			t.Fatal("test reached window end before observing the first run")
		}
		st = s.SchedulerSnapshot()
		if st.LastRunAt == nil || !strings.Contains(st.LastRunSummary, "新签到 1") ||
			!strings.Contains(st.LastRunSummary, "已处理 1/2") ||
			!strings.Contains(st.LastRunSummary, "待执行 1") {
			t.Errorf("last run not recorded before window end: %+v", st)
		}
		time.Sleep(time.Until(start.Add(12*time.Hour)) + time.Second)
		synctest.Wait()
		st = s.SchedulerSnapshot()
		if st.LastRunAt == nil || !strings.Contains(st.LastRunSummary, "共 2 个账号") ||
			!strings.Contains(st.LastRunSummary, "新签到 2") ||
			strings.Contains(st.LastRunSummary, "待执行") {
			t.Errorf("window summary missing both runs: %+v", st)
		}
	})
}

func TestAutomaticDailyActionsPersistLastRunAcrossRestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "scheduler.json")
	t.Setenv(workbuddy.SchedulerStatePathEnv, statePath)
	synctest.Test(t, func(t *testing.T) {
		schedulerTestMidnight()
		s := workbuddy.New()
		h := newFakeHostHarness(t, []workbuddy.AuthData{parsedIdentity(t, "workbuddy", "")})
		var probes, submissions int
		h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
			return schedulerCheckinResponse(reqURL, &probes, &submissions, false)
		}
		s.EnsureScheduler(h.call)
		time.Sleep(12*time.Hour + time.Second)
		synctest.Wait()
		before := s.SchedulerSnapshot()
		s.Close()
		if before.LastRunAt == nil || !strings.Contains(before.LastRunSummary, "新签到 1") {
			t.Fatalf("scheduled run not recorded: %+v", before)
		}
		restarted := workbuddy.New()
		defer restarted.Close()
		after := restarted.SchedulerSnapshot()
		if after.LastRunAt == nil || !after.LastRunAt.Equal(*before.LastRunAt) || after.LastRunSummary != before.LastRunSummary {
			t.Errorf("persisted last run mismatch: got %+v want %+v", after, before)
		}
	})
}

func schedulerTestMidnight() time.Time {
	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if midnight.Before(now) {
		midnight = midnight.AddDate(0, 0, 1)
		time.Sleep(time.Until(midnight))
	}
	return midnight
}
