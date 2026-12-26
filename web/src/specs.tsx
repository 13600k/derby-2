import type { ReactNode } from 'react';
import { labelOf, typeOf, type Facts, type Field, type State, type Type } from './api';
import { show, sources } from './format';
import { Icon, useShared } from './ui';

const main = ['context_window', 'max_output_tokens', 'input_modalities', 'tools', 'parallel_tool_calls', 'structured_output', 'reasoning', 'reasoning_efforts', 'prompt_cache', 'price_input', 'price_output'];

/** What counts for a type of model, in the order it is shown. */
export const fieldsOf = (state: State, type: Type): Field[] => {
  const keys = typeOf(state, type).fields;
  return type ? keys.flatMap((k) => state.fields.find((f) => f.key === k) ?? []) : state.fields.filter((f) => keys.includes(f.key));
};

type Column = { key: string; head: ReactNode; facts: Facts; faint?: boolean; limits?: (field: string) => boolean };
/** What agents are told about the models together. In a trial, `now` is what they are told without it. */
type Advertised = { values: Record<string, unknown>; now: Record<string, unknown>; trial: boolean };

/** What models of one type can do, side by side. Language models have many fields, so only the main ones show unless `all` is set. */
export function Specs({ type, all, columns, advertised: ad }: { type: Type; all: boolean; columns: Column[]; advertised?: Advertised }) {
  const { state } = useShared();
  const info = typeOf(state, type);
  const rows = fieldsOf(state, type).filter((f) => type || all || main.includes(f.key) && (ad?.now[f.key] !== undefined || columns.some((c) => c.facts[f.key])));
  let group = '';
  return (
    <div className="scroll"><table className="caps">
      <thead><tr><th scope="col">Capability</th>{ad && <th scope="col" className={ad.trial ? 'told trial' : 'told'}>{ad.trial ? 'Would advertise' : 'Advertised'}</th>}
        {columns.map((c) => <th scope="col" key={c.key}>{c.head}</th>)}</tr></thead>
      <tbody>{rows.map((f) => {
        const value = ad?.values[f.key], before = ad?.now[f.key];
        const changed = ad?.trial && JSON.stringify(value) !== JSON.stringify(before);
        const head = all && f.group !== group ? (group = f.group) : '';
        return [
          head && <tr key={'g' + head} className="group"><th scope="rowgroup" colSpan={(ad ? 2 : 1) + columns.length}>{head}</th></tr>,
          <tr key={f.key}>
            <th scope="row">{labelOf(info, f)}</th>
            {ad && <td className={changed ? 'told changed' : 'told'}>{value === undefined ? <span className="faint">not advertised</span> : show(f, value)}{changed && <span className="sub">now {before === undefined ? 'not advertised' : show(f, before)}</span>}</td>}
            {columns.map((c) => {
              const x = c.facts[f.key];
              return <td key={c.key} className={c.faint ? 'faint' : ''} title={x && `From ${sources[x.source]}`}>{x ? show(f, x.v) : <span className="faint">unknown</span>}{c.limits?.(f.key) && <Icon name="limit" label="sets the limit" />}</td>;
            })}
          </tr>,
        ];
      })}</tbody>
    </table></div>
  );
}
