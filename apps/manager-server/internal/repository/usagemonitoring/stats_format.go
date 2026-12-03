package usagemonitoring

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageevent"
)

// Format 2: the daily rollups group by failed. Earlier rows put all calls of a
// group under one arbitrary success/failure value.
const (
	statsFormatVersionKey = "usage_monitoring_stats_format_version"
	statsFormatVersion    = "2"
)

// rewriteStatsFormat replaces old-format daily rows, once, with rows grouped
// from the analytics cube. The cube holds every column of both daily tables and
// is small, so one short transaction swaps them and readers never see a partial
// rollup. It waits until the cube is current. Where raw events were already
// deleted, the old rows are the only history left and are kept.
func (r *repository) rewriteStatsFormat(ctx context.Context, nowMS int64) error {
	if err := r.acquireCatchUp(ctx); err != nil {
		return err
	}
	defer r.releaseCatchUp()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var version string
	err = tx.QueryRowContext(ctx, `select value from settings where key = ?`, statsFormatVersionKey).Scan(&version)
	if err == nil && version == statsFormatVersion {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	finish := func() error {
		if _, err := tx.ExecContext(ctx, `insert into settings (key, value, updated_at_ms) values (?, ?, ?)
			on conflict(key) do update set value = excluded.value, updated_at_ms = excluded.updated_at_ms`,
			statsFormatVersionKey, statsFormatVersion, nowMS); err != nil {
			return err
		}
		return tx.Commit()
	}

	var hasRows bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from usage_monitoring_account_daily_rollups_v1)
		or exists(select 1 from usage_monitoring_api_key_daily_rollups_v1)`).Scan(&hasRows); err != nil {
		return err
	}
	if !hasRows {
		return finish()
	}
	rawDeleted, err := sqliterepo.HistoricalRawDeletionExists(sqliteRowQueryer{ctx, tx})
	if err != nil {
		return err
	}
	if rawDeleted {
		log.Printf("[usage-monitoring] daily rollups keep their old success/failure split: raw events were deleted")
		return finish()
	}

	revision, err := currentStructureRevision(ctx, tx)
	if err != nil {
		return err
	}
	cube, err := stateQuery(ctx, tx, usageevent.AnalyticsCubeRollupName)
	if err != nil {
		return err
	}
	var dirty bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from `+usageevent.AnalyticsCubeDirtyTable+`)`).Scan(&dirty); err != nil {
		return err
	}
	if cube.StructureRevision != revision || (cube.Status != "ready" && cube.Status != "catching_up") || dirty {
		return nil // try again once the cube is current
	}

	for _, statement := range statsFromCubeStatements() {
		if _, err := tx.ExecContext(ctx, statement, revision, nowMS); err != nil {
			return fmt.Errorf("rewrite daily rollups: %w", err)
		}
	}
	// The daily rows now hold exactly the cube's events; stats catch-up
	// continues from the cube watermark.
	if _, err := tx.ExecContext(ctx, `update usage_monitoring_rollup_state set
		structure_revision = ?1,
		status = case when (select coalesce(max(id), 0) from usage_events) > ?2 then 'catching_up' else 'ready' end,
		backfill_last_event_id = ?2, coverage_event_id = ?2, target_event_id = ?2,
		updated_at_ms = ?3, last_error = null
		where rollup_name = ?4`, revision, cube.BackfillLastEventID, nowMS, StatsRollupName); err != nil {
		return err
	}
	started := time.Now()
	if err := finish(); err != nil {
		return err
	}
	log.Printf("[usage-monitoring] daily rollups rewritten through event %d (commit %s)", cube.BackfillLastEventID, time.Since(started).Round(time.Millisecond))
	return nil
}

type sqliteRowQueryer struct {
	ctx context.Context
	tx  *sql.Tx
}

func (q sqliteRowQueryer) QueryRow(query string, args ...any) *sql.Row {
	return q.tx.QueryRowContext(q.ctx, query, args...)
}

// statsFromCubeStatements delete and refill both daily tables; each takes the
// structure revision as ?1 and the update time as ?2.
func statsFromCubeStatements() []string {
	const sums = `sum(calls), sum(input_tokens), sum(output_tokens), sum(reasoning_tokens), sum(cached_tokens),
		sum(cache_read_tokens), sum(cache_creation_tokens), sum(long_input_tokens), sum(long_output_tokens),
		sum(long_cached_tokens), sum(long_cache_read_tokens), sum(long_cache_creation_tokens), sum(total_tokens),
		sum(zero_token_calls), sum(latency_sum_ms), sum(latency_samples), max(last_seen_ms), ?2`
	const sumColumns = `calls, input_tokens, output_tokens, reasoning_tokens, cached_tokens,
		cache_read_tokens, cache_creation_tokens, long_input_tokens, long_output_tokens,
		long_cached_tokens, long_cache_read_tokens, long_cache_creation_tokens, total_tokens,
		zero_token_calls, latency_sum_ms, latency_samples, last_seen_ms, updated_at_ms`
	statements := make([]string, 0, 4)
	for _, table := range []struct{ name, where string }{
		{"usage_monitoring_account_daily_rollups_v1", "where not (" + codexAccountDailyExcludedSQL("") + ")"},
		{"usage_monitoring_api_key_daily_rollups_v1", ""},
	} {
		statements = append(statements,
			`delete from `+table.name+` where structure_revision = ?1 and ?2 > 0`,
			fmt.Sprintf(`insert into %s (
				structure_revision, bucket_ms, account_snapshot, auth_label_snapshot, provider, auth_provider_snapshot,
				auth_account_id_snapshot, auth_index, source, source_hash, auth_file_snapshot, api_key_hash,
				executor_type, model, billing_model, pricing_model, service_tier, context_threshold_tokens, failed,
				%s)
			select ?1, timestamp_ms - timestamp_ms %% %d, account_snapshot, auth_label_snapshot, provider,
				auth_provider_snapshot, auth_account_id_snapshot, auth_index, source, source_hash, auth_file_snapshot,
				api_key_hash, executor_type, analytics_model_value, billing_model_value, pricing_model_value,
				service_tier, context_threshold_tokens_value, failed, %s
			from %s %s
			group by 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19`,
				table.name, sumColumns, dayMS, sums, usageevent.AnalyticsCubeTable, table.where))
	}
	return statements
}
