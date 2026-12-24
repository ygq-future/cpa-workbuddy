package workbuddy

import (
	"errors"
	"strings"
	"testing"
)

func TestSummarizeDailyResultsReportsProgressAndAllOutcomes(t *testing.T) {
	results := func(outcomes ...string) []DailyActionResult {
		out := make([]DailyActionResult, 0, len(outcomes))
		for _, outcome := range outcomes {
			out = append(out, DailyActionResult{Outcome: outcome})
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		results  []DailyActionResult
		progress schedulerSummaryProgress
		want     []string
	}{
		{
			name:     "window in progress shows processed and pending totals",
			results:  results("claimed", "claimed", "claimed"),
			progress: schedulerSummaryProgress{total: 6, pending: 3},
			want:     []string{"窗口进行中", "已处理 3/6 个账号", "新签到 3", "已签到 0", "失败 0", "待执行 3"},
		},
		{
			name:     "finished window accounts for every outcome",
			results:  results("claimed", "done", "failed", "inactive", "ineligible", "pending"),
			progress: schedulerSummaryProgress{total: 6},
			want:     []string{"共 6 个账号", "新签到 1", "已签到 1", "失败 1", "活动未开启 1", "不可用 1", "待签到 1"},
		},
		{
			name:     "skipped accounts are counted apart from results",
			results:  results("claimed"),
			progress: schedulerSummaryProgress{total: 3, pending: 1},
			want:     []string{"已处理 2/3 个账号", "新签到 1", "跳过 1", "待执行 1"},
		},
		{
			name:     "missed accounts are counted at window close",
			results:  results("claimed", "done"),
			progress: schedulerSummaryProgress{total: 4, missed: 2},
			want:     []string{"共 4 个账号", "新签到 1", "已签到 1", "未执行 2"},
		},
		{
			name:     "window with no executed accounts is explicit",
			results:  nil,
			progress: schedulerSummaryProgress{total: 3, missed: 3},
			want:     []string{"窗口已结束", "共 3 个账号均未执行"},
		},
		{
			name:     "no accounts",
			results:  nil,
			progress: schedulerSummaryProgress{},
			want:     []string{"无可用账号"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeDailyResults(tc.results, nil, tc.progress)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("summary %q does not contain %q", got, want)
				}
			}
		})
	}
	if got := summarizeDailyResults(nil, errors.New("probe failed"), schedulerSummaryProgress{}); !strings.Contains(got, "执行失败: probe failed") {
		t.Errorf("error summary: %q", got)
	}
	if got := summarizeDailyResults(results("claimed"), errors.New("probe failed"), schedulerSummaryProgress{total: 1}); !strings.Contains(got, "新签到 1") || !strings.Contains(got, "最后一次检查账号失败: probe failed") {
		t.Errorf("partial error summary: %q", got)
	}
}
