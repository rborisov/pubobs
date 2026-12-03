/**
 * Wrap an async job so overlapping triggers never run it concurrently: a
 * trigger arriving while it runs schedules exactly one more run afterwards.
 * Overlapping callers resolve immediately; errors from `run` are swallowed
 * (the job reports its own failures).
 */
export function coalesce(run: () => Promise<void>): () => Promise<void> {
  let running = false;
  let rerun = false;
  return async () => {
    if (running) { rerun = true; return; }
    running = true;
    try {
      do {
        rerun = false;
        try { await run(); } catch { /* the job reports its own failures */ }
      } while (rerun);
    } finally {
      running = false;
    }
  };
}
