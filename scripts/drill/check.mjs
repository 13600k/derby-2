// Says what passed and what didn't, and ends with an error if anything failed.
let failed = 0;
const t0 = Date.now();
export const check = (name, ok, detail = '') => { if (!ok) failed++; console.log(`${ok ? 'pass' : 'FAIL'} ${((Date.now() - t0) / 1000).toFixed(1).padStart(5)}s  ${name}${detail ? `  [${String(detail).replace(/\s+/g, ' ').slice(0, 260)}]` : ''}`); };
export const attempt = async (name, fn) => { try { await fn(); } catch (e) { check(name, false, e?.stack?.slice(0, 500) ?? e); } };
export const done = () => process.exit(failed ? 1 : 0);
