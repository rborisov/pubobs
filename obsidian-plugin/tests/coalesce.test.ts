import { coalesce } from '../src/coalesce';

describe('coalesce', () => {
  it('runs once when idle', async () => {
    const run = jest.fn(async () => {});
    await coalesce(run)();
    expect(run).toHaveBeenCalledTimes(1);
  });
  it('overlapping triggers cause exactly one extra run, never concurrent', async () => {
    let active = 0, max = 0, calls = 0;
    const run = async () => {
      calls++; active++; max = Math.max(max, active);
      await new Promise(r => setTimeout(r, 5));
      active--;
    };
    const t = coalesce(run);
    const first = t();
    await t(); await t(); await t();
    await first;
    expect(calls).toBe(2);
    expect(max).toBe(1);
  });
  it('survives a throwing run', async () => {
    const run = jest.fn().mockRejectedValueOnce(new Error('x')).mockResolvedValue(undefined);
    const t = coalesce(run);
    await t();
    await t();
    expect(run).toHaveBeenCalledTimes(2);
  });
});
