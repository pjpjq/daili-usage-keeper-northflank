import { describe, expect, it } from 'vitest';
import { filterSelectOptions, type SelectOption } from './Select';

const options: SelectOption[] = [
  { value: '__all__', label: '全部' },
  { value: 'dots3-note-prev', label: 'dots3-note-prev' },
  { value: 'cline-free/nemotron-3.5-super-vl', label: 'cline-free/nemotron-3.5-super-vl' },
  { value: 'deepseek/deepseek-v4.1-flash-1017-free', label: 'deepseek/deepseek-v4.1-flash-1017-free' },
];

describe('filterSelectOptions', () => {
  it('returns all options when query is empty or whitespace', () => {
    expect(filterSelectOptions(options, '')).toBe(options);
    expect(filterSelectOptions(options, '   ')).toBe(options);
  });

  it('filters case-insensitively across multiple space-separated tokens', () => {
    const matched = filterSelectOptions(options, 'DEEPSEEK 4.1 free');
    expect(matched.map((o) => o.value)).toEqual(['deepseek/deepseek-v4.1-flash-1017-free']);
  });

  it('returns empty array when no option matches', () => {
    expect(filterSelectOptions(options, 'nonexistent-model-xyz')).toEqual([]);
  });
});
