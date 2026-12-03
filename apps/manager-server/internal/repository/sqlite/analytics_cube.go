package sqlite

import (
	"database/sql"
	"fmt"
)

// usageAnalyticsHourlySourceColumns are the usage_events columns the analytics
// cube is derived from; changing one invalidates the event's hour.
const usageAnalyticsHourlySourceColumns = `timestamp_ms, model, requested_model, resolved_model, service_tier, api_key_hash,
	provider, auth_provider_snapshot, auth_file_snapshot, auth_index, source, source_hash, account_snapshot,
	auth_label_snapshot, auth_account_id_snapshot, auth_project_id_snapshot, executor_type, failed,
	normalized_total_input_tokens, input_tokens, output_tokens, reasoning_tokens, cached_tokens, cache_tokens,
	cache_read_tokens, cache_creation_tokens, total_tokens, latency_ms, ttft_ms`

// ensureUsageAnalyticsHourly creates the analytics cube (see
// usageevent/analytics_cube.go). The derived worker fills it.
func ensureUsageAnalyticsHourly(db *sql.DB) error {
	// Only events already inside the cube need invalidation; newer ones are read
	// raw until catch-up reaches them.
	rolledUp := func(row string) string {
		return row + `.id <= coalesce((select backfill_last_event_id from usage_monitoring_rollup_state
			where rollup_name = 'analytics_hourly_v1'), 0)`
	}
	markDirty := func(row string) string {
		return `insert or ignore into usage_analytics_hourly_dirty_v1(hour_ms)
			values (` + row + `.timestamp_ms - ` + row + `.timestamp_ms % 3600000);`
	}
	statements := []string{
		`create table if not exists usage_analytics_hourly_v1 (
			timestamp_ms integer not null,
			model text not null,
			requested_model text not null,
			analytics_model_value text not null,
			billing_model_value text not null,
			pricing_model_value text not null,
			context_threshold_tokens_value integer not null,
			service_tier text not null,
			api_key_hash text not null,
			provider text not null,
			auth_provider_snapshot text not null,
			auth_file_snapshot text not null,
			auth_index text not null,
			source text not null,
			source_hash text not null,
			account_snapshot text not null,
			auth_label_snapshot text not null,
			auth_account_id_snapshot text not null,
			auth_project_id_snapshot text not null,
			executor_type text not null,
			failed integer not null,
			calls integer not null,
			input_tokens integer not null,
			output_tokens integer not null,
			reasoning_tokens integer not null,
			cached_tokens integer not null,
			cache_read_tokens integer not null,
			cache_creation_tokens integer not null,
			long_input_tokens integer not null,
			long_output_tokens integer not null,
			long_cached_tokens integer not null,
			long_cache_read_tokens integer not null,
			long_cache_creation_tokens integer not null,
			total_tokens integer not null,
			zero_token_calls integer not null,
			latency_sum_ms integer not null,
			latency_samples integer not null,
			first_seen_ms integer not null,
			last_seen_ms integer not null,
			latency_values text not null,
			ttft_values text not null,
			primary key (timestamp_ms, model, requested_model, analytics_model_value, billing_model_value,
				pricing_model_value, context_threshold_tokens_value, service_tier, api_key_hash, provider,
				auth_provider_snapshot, auth_file_snapshot, auth_index, source, source_hash, account_snapshot,
				auth_label_snapshot, auth_account_id_snapshot, auth_project_id_snapshot, executor_type, failed)
		)`,
		`create table if not exists usage_analytics_hourly_dirty_v1 (hour_ms integer primary key)`,
		`insert or ignore into usage_monitoring_rollup_state (
			rollup_name, schema_version, status, target_event_id, updated_at_ms
		) select 'analytics_hourly_v1', 1,
			case when exists (select 1 from usage_events limit 1) then 'pending' else 'ready' end,
			coalesce((select max(id) from usage_events), 0), 0`,
		`create trigger if not exists trg_usage_analytics_hourly_insert after insert on usage_events
			when ` + rolledUp("new") + `
			begin ` + markDirty("new") + ` end`,
		`create trigger if not exists trg_usage_analytics_hourly_delete after delete on usage_events
			when ` + rolledUp("old") + `
			begin ` + markDirty("old") + ` end`,
		`create trigger if not exists trg_usage_analytics_hourly_update after update of ` +
			usageAnalyticsHourlySourceColumns + ` on usage_events
			when ` + rolledUp("old") + `
			begin ` + markDirty("old") + ` ` + markDirty("new") + ` end`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			return fmt.Errorf("ensure usage analytics cube: %w", err)
		}
	}
	return nil
}
