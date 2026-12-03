import { describe, expect, it } from 'vitest';
import type { AccountRow } from '@/features/accounts/model/accountRows';
import { buildAccountQuotaDisplayWindows } from '@/features/accounts/model/accountQuotaDisplayWindows';
import { buildAccountQuotaSnapshotWriteEntries } from '@/features/accounts/model/accountQuotaSnapshots';
import { buildAccountQuotaWindowDefinitions } from '@/features/accounts/model/accountQuotaWindowDefinitions';
import { MISTRAL_CONFIG } from '@/components/quota';
import { parseCursorQuotaPayload, parseMistralQuotaPayload } from './externalProviderQuota';

describe('external provider quota history', () => {
  it('persists Mistral allowances as calendar-month cycles that abut across month lengths', () => {
    const raw = { name: 'mistral.json', provider: 'mistral', type: 'mistral', auth_index: 'a1' };
    const row = {
      selectionKey: 'mistral.json\u0000a1',
      fileName: 'mistral.json',
      provider: 'mistral',
      authIndex: 'a1',
      raw,
    } as unknown as AccountRow;
    const cycleFor = (resetAt: string) => {
      const observedAtMs = Date.parse(resetAt) - 1000;
      const quota = parseMistralQuotaPayload(
        { vibe_budget: { usage_percentage: 4, initial_budget: 150, reset_at: resetAt } },
        { observedAtMs }
      )!;
      const display = buildAccountQuotaDisplayWindows(row, {
        stores: {
          mistralQuota: {
            [MISTRAL_CONFIG.getStoreKey!(row.raw)]: MISTRAL_CONFIG.buildSuccessState(
              quota,
              row.raw
            ),
          },
        },
        translateQuotaWindowLabel: (label?: string) => label ?? '',
        nowMs: observedAtMs,
      } as unknown as Parameters<typeof buildAccountQuotaDisplayWindows>[1]);
      const [entry] = buildAccountQuotaSnapshotWriteEntries(
        [row],
        new Map([[row.selectionKey, buildAccountQuotaWindowDefinitions(display, observedAtMs)]])
      );
      return entry.windows[0];
    };

    const january = cycleFor('2027-02-01T00:00:00Z');
    const february = cycleFor('2027-03-01T00:00:00Z');

    expect(january).toMatchObject({
      provider_window_id: 'mistral:vibe-code-allowance',
      window_mode: 'calendar',
      boundary_accuracy: 'exact',
      cycle_start_ms: Date.parse('2027-01-01T00:00:00Z'),
      used_percent: 4,
    });
    expect(february.cycle_start_ms).toBe(january.cycle_end_ms);
  });

  it('treats the Cursor startOfMonth fallback as the cycle start of a partial inventory', () => {
    const quota = parseCursorQuotaPayload(null, {
      authUsagePayload: {
        'gpt-4': { numRequests: 5, maxRequestUsage: 500 },
        startOfMonth: '2026-11-09T06:20:30.000Z',
      },
    })!;

    expect(quota.quotaInventoryObserved).toBe(false);
    expect(quota.windows[0].resetAtMs).toBe(Date.parse('2026-12-09T06:20:30.000Z'));
  });
});
