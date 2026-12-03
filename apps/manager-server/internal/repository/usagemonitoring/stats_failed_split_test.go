package usagemonitoring_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

// Failed and successful calls of one identity, model and day must stay apart in
// the daily rollups, and rows written before that was true must be replaced by
// rows identical to what catch-up writes now.
func TestDailyRollupsKeepFailedApartAndOldRowsAreRewritten(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, db := openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = sqlDB.Close() })

	base := time.Date(2026, time.January, 5, 23, 50, 0, 0, time.UTC)
	events := make([]usage.Event, 0, 40)
	for i := range 40 {
		at := base.Add(time.Duration(i) * time.Minute) // two UTC days
		latency := int64(100 + i)
		event := usage.Event{
			EventHash:       fmt.Sprintf("%064d", i+1),
			TimestampMS:     at.UnixMilli(),
			Timestamp:       at.Format(time.RFC3339Nano),
			CreatedAtMS:     at.UnixMilli(),
			Model:           []string{"gpt-test", "gpt-other"}[i%2],
			APIKeyHash:      "key",
			AuthIndex:       "1",
			AccountSnapshot: "one@example.com",
			Failed:          i%5 == 0,
			InputTokens:     int64(i),
			CachedTokens:    int64(i % 3),
			TotalTokens:     int64(i % 7),
			LatencyMS:       &latency,
		}
		if i%4 == 0 {
			// Left out of the account rollup, kept in the API key rollup.
			event.AuthProviderSnapshot = "codex"
			event.AuthProjectIDSnapshot = "codex-account-id:v1:abc"
		}
		events = append(events, event)
	}
	if _, err := db.InsertEvents(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	catchUp := func(db *store.Store) {
		t.Helper()
		for _, step := range []func(context.Context, int, int64) (store.UsageMonitoringCatchUpResult, error){
			db.CatchUpUsageAnalyticsCube, db.CatchUpUsageMonitoringStats,
		} {
			for range 20 {
				result, err := step(ctx, 7, 1)
				if err != nil {
					t.Fatalf("catch up: %v", err)
				}
				if !result.Pending {
					break
				}
			}
		}
	}
	tables := []string{"usage_monitoring_account_daily_rollups_v1", "usage_monitoring_api_key_daily_rollups_v1"}
	dump := func(sqlDB *sql.DB) map[string][]string {
		t.Helper()
		result := map[string][]string{}
		for _, table := range tables {
			rows, err := sqlDB.Query(`select * from ` + table + `
				order by bucket_ms, model, auth_provider_snapshot, failed`)
			if err != nil {
				t.Fatalf("read %s: %v", table, err)
			}
			columns, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				if err := rows.Scan(pointers...); err != nil {
					t.Fatalf("scan %s: %v", table, err)
				}
				row := make([]string, 0, len(columns))
				for i, column := range columns {
					if column != "updated_at_ms" {
						row = append(row, fmt.Sprintf("%s=%v", column, values[i]))
					}
				}
				result[table] = append(result[table], strings.Join(row, " "))
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}

	catchUp(db)
	for table, want := range map[string]string{tables[0]: "24/6", tables[1]: "32/8"} {
		var succeeded, failed int
		if err := sqlDB.QueryRow(`select coalesce(sum(case when failed = 0 then calls end), 0),
			coalesce(sum(case when failed = 1 then calls end), 0) from `+table).Scan(&succeeded, &failed); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		if got := fmt.Sprintf("%d/%d", succeeded, failed); got != want {
			t.Errorf("%s success/failure = %s, want %s", table, got, want)
		}
	}
	want := dump(sqlDB)

	// What an older server left behind: wrong rows and no format marker.
	for _, table := range tables {
		if _, err := sqlDB.Exec(`update ` + table + ` set calls = calls + 100`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sqlDB.Exec(`delete from settings where key = 'usage_monitoring_stats_format_version'`); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, reopenedStore := openMonitoringRepositoryStore(t, path)
	t.Cleanup(func() { _ = reopened.Close() })
	catchUp(reopenedStore)
	if got := dump(reopened); !reflect.DeepEqual(got, want) {
		t.Fatalf("rewritten rollups differ\ngot:  %v\nwant: %v", got, want)
	}
}
