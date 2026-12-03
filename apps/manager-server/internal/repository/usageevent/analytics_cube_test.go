package usageevent_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageevent"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagemonitoring"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

// The cube is only a faster way to read usage_events: every analytics answer it
// gives, percentiles included, must equal the answer computed from raw rows,
// whatever was inserted, updated or deleted since the last catch-up.
func TestAnalyticsCubeAnswersEqualRawAnswers(t *testing.T) {
	ctx := context.Background()
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`insert into model_prices(model, prompt_per_1m, completion_per_1m, cache_per_1m, updated_at_ms) values ('model-a', 1, 1, 1, 1)`)
	exec(`insert into model_price_context_tiers(model, threshold_tokens, prompt_per_1m, completion_per_1m, cache_per_1m) values ('model-a', 1000, 2, 2, 2)`)

	events := usageevent.New(db)
	rollups := usagemonitoring.New(db)
	base := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	insert := func(from, to int, at func(int) time.Time) {
		t.Helper()
		batch := make([]usage.Event, 0, to-from)
		for i := from; i < to; i++ {
			timestamp := at(i)
			event := usage.Event{
				EventHash:   fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "cube-%d", i))),
				TimestampMS: timestamp.UnixMilli(),
				Timestamp:   timestamp.Format(time.RFC3339Nano),
				CreatedAtMS: timestamp.UnixMilli(),
				Model:       []string{"model-a", "model-b"}[i%2],
				APIKeyHash:  []string{"key-1", "key-2", ""}[i%3],
				// A credential keeps one provider and account.
				Provider:        []string{"codex", "claude"}[i%7%2],
				AuthIndex:       []string{"1", "2"}[i%7%2],
				AccountSnapshot: []string{"one@example.com", "two@example.com"}[i%7%2],
				Source:          "source",
				// A relabelled credential: two labels inside one hour.
				AuthLabelSnapshot: []string{"old label", "new label", ""}[i%5%3],
				ServiceTier:       []string{"", "priority"}[i%11%2],
				InputTokens:       int64(i%13) * 200,
				OutputTokens:      int64(i % 5),
				CachedTokens:      int64(i % 3),
				TotalTokens:       int64(i%13)*200 + int64(i%5),
				Failed:            i%9 == 0,
			}
			if i%4 != 0 {
				latency := int64(100 + (i*37)%900)
				event.LatencyMS = &latency
			}
			if i%6 != 0 {
				ttft := int64(10 + (i*53)%400)
				event.TTFTMS = &ttft
			}
			batch = append(batch, event)
		}
		if _, err := events.InsertBatch(ctx, batch); err != nil {
			t.Fatalf("insert events: %v", err)
		}
	}
	catchUp := func() {
		t.Helper()
		for i := 0; i < 500; i++ {
			// Small batches make later batches add to existing cells.
			result, err := rollups.CatchUpAnalyticsCube(ctx, 23, 1)
			if err != nil {
				t.Fatalf("catch up: %v", err)
			}
			if !result.Pending {
				return
			}
		}
		t.Fatal("catch up did not finish")
	}
	location, err := time.LoadLocation("Asia/Ho_Chi_Minh")
	if err != nil {
		t.Fatal(err)
	}
	// Starts and ends inside an hour so both raw edges are exercised.
	whole := usageevent.AnalyticsFilter{
		FromMS:        base.Add(90 * time.Minute).UnixMilli(),
		ToMS:          base.Add(70*time.Hour + 30*time.Minute).UnixMilli(),
		IncludeFailed: true,
	}
	with := func(change func(*usageevent.AnalyticsFilter)) usageevent.AnalyticsFilter {
		filter := whole
		change(&filter)
		return filter
	}
	filters := map[string]usageevent.AnalyticsFilter{
		"all":     whole,
		"model":   with(func(f *usageevent.AnalyticsFilter) { f.Models = []string{"model-a"} }),
		"api key": with(func(f *usageevent.AnalyticsFilter) { f.APIKeyHashes = []string{"key-2"} }),
		"account": with(func(f *usageevent.AnalyticsFilter) {
			f.Accounts = []string{"two@example.com"}
			f.Providers = []string{"codex"}
			f.IncludeFailed = false
		}),
		"failed": with(func(f *usageevent.AnalyticsFilter) { f.FailedOnly = true }),
	}

	// Rows are compared as sorted text: ties may be returned in either order.
	rows := func(value any, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		return []string{fmt.Sprintf("%+v", value)}
	}
	sorted := func(values []string) []string { slices.Sort(values); return values }
	answers := func(filter usageevent.AnalyticsFilter) map[string][]string {
		result := map[string][]string{}
		result["aggregate"] = rows(events.AggregateWithFilter(ctx, filter))
		result["latency summary"] = rows(events.LatencySummaryWithFilter(ctx, filter))
		result["active days"] = rows(events.ActiveDaysWithFilter(ctx, filter, location))
		result["zero token models"] = rows(events.ZeroTokenModelsWithFilter(ctx, filter))
		list := func(name string, slice any, err error) {
			t.Helper()
			result[name] = sorted(splitRows(t, slice, err))
		}
		models, err := events.ModelStatsWithFilter(ctx, filter, 0)
		list("model stats", models, err)
		channels, err := events.ChannelModelStatsWithFilter(ctx, filter)
		list("channel stats", channels, err)
		failures, err := events.FailureSourcesWithFilter(ctx, filter)
		list("failure sources", failures, err)
		accounts, err := events.AccountModelStatsWithFilter(ctx, filter)
		list("account stats", accounts, err)
		keys, err := events.APIKeyModelStatsWithFilter(ctx, filter)
		list("api key stats", keys, err)
		credentials, err := events.CredentialModelStatsWithFilter(ctx, filter)
		list("credential stats", credentials, err)
		heatmap, err := events.HeatmapWithFilter(ctx, filter, location)
		list("heatmap", heatmap, err)
		hours, err := events.HourlyDistributionWithFilter(ctx, filter, location)
		list("hourly distribution", hours, err)
		for _, granularity := range []string{"hour", "day"} {
			timeline, err := events.TimelineWithFilter(ctx, filter, granularity, location)
			list("timeline "+granularity, timeline, err)
			keyTimeline, err := events.APIKeyTimelineWithFilter(ctx, filter, granularity, location)
			list("api key timeline "+granularity, keyTimeline, err)
			credentialTimeline, err := events.CredentialTimelineWithFilter(ctx, filter, granularity, location)
			list("credential timeline "+granularity, credentialTimeline, err)
			percentiles, err := events.LatencyPercentilesWithFilter(ctx, filter, granularity, location)
			list("latency percentiles "+granularity, percentiles, err)
		}
		return result
	}
	setStatus := func(status string) {
		exec(`update usage_monitoring_rollup_state set status = ? where rollup_name = ?`, status, usageevent.AnalyticsCubeRollupName)
	}
	compare := func(stage string) {
		t.Helper()
		var status string
		if err := db.QueryRow(`select status from usage_monitoring_rollup_state where rollup_name = ?`,
			usageevent.AnalyticsCubeRollupName).Scan(&status); err != nil {
			t.Fatal(err)
		}
		for name, filter := range filters {
			setStatus("rebuilding") // forces the raw statements
			want := answers(filter)
			setStatus(status)
			got := answers(filter)
			for query := range want {
				if !slices.Equal(got[query], want[query]) {
					diff := func(a, b []string) (out []string) {
						for _, v := range a {
							if !slices.Contains(b, v) {
								out = append(out, v)
							}
						}
						return out
					}
					c, r := diff(got[query], want[query]), diff(want[query], got[query])
					t.Errorf("%s, filter %q, %s differs %d/%d\ncube: %.900v\nraw:  %.900v", stage, name, query, len(got[query]), len(want[query]), c[:min(1, len(c))], r[:min(1, len(r))])
				}
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}

	insert(0, 400, func(i int) time.Time { return base.Add(time.Duration(i) * 11 * time.Minute) })
	catchUp()
	compare("caught up")

	// Newer than the watermark, one of them backdated into a rolled up hour.
	insert(400, 430, func(i int) time.Time { return base.Add(time.Duration(i-380) * 97 * time.Minute) })
	compare("with a raw tail")

	exec(`delete from usage_events where id in (30, 31, 200)`)
	exec(`update usage_events set output_tokens = output_tokens + 1000, latency_ms = 5000 where id in (50, 120)`)
	exec(`update usage_events set timestamp_ms = timestamp_ms + 7200000, model = 'model-b' where id = 80`)
	compare("after raw changes")

	catchUp()
	var dirty int
	if err := db.QueryRow(`select count(*) from usage_analytics_hourly_dirty_v1`).Scan(&dirty); err != nil || dirty != 0 {
		t.Fatalf("dirty hours after catch-up = %d, %v", dirty, err)
	}
	compare("repaired")

	// A pricing structure change invalidates the stored context bands.
	exec(`update model_price_context_tiers set threshold_tokens = 1500 where model = 'model-a'`)
	compare("before the pricing rebuild")
	catchUp()
	compare("after the pricing rebuild")

	// Guard against the comparison passing because the cube was never read.
	before := rows(events.AggregateWithFilter(ctx, whole))
	exec(`update usage_analytics_hourly_v1 set calls = calls * 2`)
	if slices.Equal(before, rows(events.AggregateWithFilter(ctx, whole))) {
		t.Fatal("aggregate did not read the cube")
	}
}

var fraction = regexp.MustCompile(`\b\d+\.\d+\b`)

func splitRows(t *testing.T, slice any, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	value := reflect.ValueOf(slice)
	result := make([]string, 0, value.Len())
	for i := range value.Len() {
		row := fmt.Sprintf("%+v", value.Index(i).Interface())
		// One path averages sums, the other averages averages.
		result = append(result, fraction.ReplaceAllStringFunc(row, func(text string) string {
			number, _ := strconv.ParseFloat(text, 64)
			return strconv.FormatFloat(number, 'f', 6, 64)
		}))
	}
	return result
}
