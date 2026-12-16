import { describe, expect, it } from 'vitest';
import type { UsageCredential } from '@/lib/types';
import { buildCredentialRows, getTopCredentialRows } from './CredentialStatsCard';

const usageCredential = (overrides: Partial<UsageCredential>): UsageCredential => ({
  source: '',
  source_type: '',
  source_key: '',
  success_count: 0,
  failure_count: 0,
  total_count: 0,
  ...overrides,
});

describe('CredentialStatsCard helpers', () => {
  it('sorts credentials by total request count descending', () => {
    const credentials = [
      usageCredential({
        source: 'low',
        source_key: 'auth:low',
        success_count: 1,
        total_count: 1,
      }),
      usageCredential({
        source: 'High Provider',
        source_type: 'openai',
        source_key: 'provider:2',
        success_count: 8,
        failure_count: 2,
        total_count: 10,
      }),
    ] satisfies UsageCredential[];

    const rows = buildCredentialRows(credentials);

    expect(rows.map((row) => row.displayName)).toEqual(['High Provider', 'low']);
    expect(rows[0]).toMatchObject({
      key: 'provider:2',
      success: 8,
      failure: 2,
      total: 10,
      successRate: 80,
    });
  });

  it('preserves source_type for the credential tag', () => {
    const credentials = [
      usageCredential({
        source: 'OpenAI Mirror',
        source_type: 'openai',
        source_key: 'provider:1',
      }),
    ] satisfies UsageCredential[];

    const rows = buildCredentialRows(credentials);

    expect(rows[0].type).toBe('openai');
  });

  it('falls back to success plus failure when total count is empty', () => {
    const credentials = [
      usageCredential({
        source: 'fallback-total',
        success_count: 3,
        failure_count: 2,
        total_count: 0,
      }),
    ] satisfies UsageCredential[];

    const rows = buildCredentialRows(credentials);

    expect(rows[0].total).toBe(5);
    expect(rows[0].successRate).toBe(60);
  });

  it('returns only the top 10 non-empty credential rows', () => {
    const credentials = [
      usageCredential({
        source: 'empty',
        source_key: 'auth:empty',
      }),
      ...Array.from({ length: 12 }, (_, index) => usageCredential({
        source: `credential-${index + 1}`,
        source_key: `auth:${index + 1}`,
        success_count: index + 1,
        total_count: index + 1,
      })),
    ] satisfies UsageCredential[];

    const rows = buildCredentialRows(credentials);
    const topRows = getTopCredentialRows(rows);

    expect(topRows).toHaveLength(10);
    expect(topRows[0].displayName).toBe('credential-12');
    expect(topRows[9].displayName).toBe('credential-3');
    expect(topRows.some((row) => row.displayName === 'empty')).toBe(false);
  });
});
