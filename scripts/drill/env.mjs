// Where the drills run. Passwords and keys stay in DERBY2_DRILL, outside the repo.
import { readFileSync } from 'node:fs';
const need = (n) => process.env[n] ?? (console.error(`Set ${n}; see scripts/drill/README.md.`), process.exit(2));
export const host = need('DERBY2_HOST'), address = need('DERBY2_ADDRESS'), dir = need('DERBY2_DRILL');
export const agents = `http://${address}:8420`, admin = `http://${address}:8421`;
export const secret = (f) => readFileSync(`${dir}/${f}`, 'utf8').trim();
